package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// New speaker detection for a whole podcast ("Podcast settings -> Speakers").
//
// Switched on for a podcast, every finished episode whose speakers were not
// detected with the current engine and settings gets a new version: same
// transcript, new speakers, the corrections made by hand carried over. It is
// done when nothing else is waiting - by the helpers' computers for a server, by
// "Start transcribing" otherwise. An episode stays finished and readable until
// its new version is there; what is left to do is worked out each time, so
// switching it off just stops it.

const (
	redoOff     = 0
	redoReplace = 1 // previous version removed if nobody corrected it
	redoKeep    = 2 // previous versions all stay

	minNemotronWorker = "0.45.0"
)

// minDiarizeVersion: what a helper needs for speaker detection with this model.
func minDiarizeVersion(model string) string {
	if model == nemotronKey {
		return minNemotronWorker
	}
	return minDiarizeWorker
}

func (s *Store) FeedRedo(feedID int64) (mode int) {
	s.db.QueryRow(`SELECT redo_speakers FROM feeds WHERE id=?`, feedID).Scan(&mode)
	return
}

func (s *Store) SetFeedRedo(feedID int64, mode int) error {
	_, err := s.db.Exec(`UPDATE feeds SET redo_speakers=? WHERE id=?`, mode, feedID)
	return err
}

type redoEpisode struct {
	EpisodeID, VersionID, FeedID int64
	Title                        string
	Mode                         int
}

const redoWhere = `e.status='done' AND v.status='done' AND v.audio_file<>'' AND substr(v.diarize_info,1,?)<>?`

// redoWaiting: the episodes still to do, newest first.
func (s *Store) redoWaiting(skip map[int64]time.Time) []redoEpisode {
	info := diarizeOptsFrom(s, 0).String()
	rows, err := s.db.Query(`SELECT e.id, v.id, f.id, e.title, f.redo_speakers
		FROM feeds f JOIN episodes e ON e.feed_id=f.id JOIN versions v ON v.id=e.active_version_id
		WHERE f.redo_speakers>0 AND `+redoWhere+` ORDER BY e.pub_date DESC, e.id DESC`, len([]rune(info)), info)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []redoEpisode
	for rows.Next() {
		var r redoEpisode
		if rows.Scan(&r.EpisodeID, &r.VersionID, &r.FeedID, &r.Title, &r.Mode) != nil {
			return nil
		}
		if t, bad := skip[r.VersionID]; bad && time.Since(t) < reidentRetryFail {
			continue
		}
		out = append(out, r)
	}
	return out
}

type redoInfo struct {
	Mode        int
	Engine      string
	Left, Total int
	NoAudio     int
	HelpersOnly bool
}

func (s *Server) redoSummary(feedID int64) redoInfo {
	o := diarizeOptsFrom(s.st, 0)
	info := o.String()
	r := redoInfo{Mode: s.st.FeedRedo(feedID), Engine: strings.SplitN(diarizeModelByKey(o.Model).Label, " – ", 2)[0], HelpersOnly: s.helpersOnly()}
	s.st.db.QueryRow(`SELECT COUNT(*) FROM episodes e JOIN versions v ON v.id=e.active_version_id WHERE e.feed_id=? AND `+redoWhere,
		feedID, len([]rune(info)), info).Scan(&r.Left)
	s.st.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(v.audio_file=''),0) FROM episodes e JOIN versions v ON v.id=e.active_version_id
		WHERE e.feed_id=? AND v.status='done'`, feedID).Scan(&r.Total, &r.NoAudio)
	return r
}

func (s *Server) handleFeedRedo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	to := fmt.Sprintf("/feeds/%d#speakers", id)
	mode, msg := redoOff, "Stopped. Episodes that are done stay as they are."
	if r.FormValue("action") == "start" {
		mode = redoReplace
		if r.FormValue("keep") == "1" {
			mode = redoKeep
		}
		msg = "Switched on. It is done after “Start transcribing”, when nothing else is waiting."
		if s.helpersOnly() {
			msg = "Switched on. Helpers' computers do it after “Start transcribing”, when no new episode is waiting."
		}
	}
	if err := s.st.SetFeedRedo(id, mode); err != nil {
		back(w, r, to, "", err.Error())
		return
	}
	back(w, r, to, msg, "")
}

// dropReplaced removes the version a redo started from, if the podcast is set to
// that and nobody worked on it: such a version can be made again any time.
func dropReplaced(st *Store, from Version, now int64, mode int) {
	if mode != redoReplace || from.ID == now || hasManualCorrections(st, from.ID) {
		return
	}
	if err := st.DeleteVersion(from.ID); err != nil {
		logf("   warning: could not remove version %d: %v", from.ID, err)
	}
}

// ---------------------------------------------------------------- for helpers

func (s *Server) claimRedo(u *User, device, workerVersion string) (*Job, error) {
	model := diarizeOptsFrom(s.st, 0).Model
	if !versionAtLeast(workerVersion, minDiarizeVersion(model)) {
		return nil, nil
	}
	identClaimMu.Lock()
	defer identClaimMu.Unlock()
	for _, t := range s.st.redoWaiting(s.idents.skip()) {
		v, err := s.st.Version(t.VersionID)
		if err != nil || !fileExists(filepath.Join(P.Audio, v.AudioFile)) {
			s.idents.fail(t.VersionID)
			continue
		}
		f, err := s.st.Feed(t.FeedID)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 24)
		rand.Read(b)
		lease := base64.RawURLEncoding.EncodeToString(b)
		s.idents.add(lease, identLease{Kind: jobDiarize, EpisodeID: t.EpisodeID, VersionID: v.ID, UserID: u.ID, Title: t.Title, User: u.Name,
			Device: device, Since: time.Now(), Expires: time.Now().Add(identLeaseTime)})
		logf("Episode %d (%s): new speaker detection handed to %s", t.EpisodeID, t.Title, whoOn(u.Name, device))
		return &Job{Lease: lease, EpisodeID: t.EpisodeID, Title: t.Title, Podcast: f.Title, Kind: jobDiarize, SourceVersion: v.ID,
			AudioURL: "/audio/" + v.AudioFile, Language: f.Language, NumSpeakers: f.NumSpeakers, VAD: f.VAD,
			Diarize: diarizeOptsFrom(s.st, f.NumSpeakers)}, nil
	}
	return nil, nil
}

func (s *Server) handleRedoResult(w http.ResponseWriter, r *http.Request, u *User, lease string, l identLease) {
	res, err := readIdentResult(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	who := whoOn(u.Name, l.Device)
	v, err := s.storeRedo(r.Context(), l, res, u)
	s.idents.end(lease)
	if err != nil {
		s.idents.fail(l.VersionID)
		logf("Episode %d (%s): new speaker detection by %s not used: %v", l.EpisodeID, l.Title, who, err)
		apiError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	s.st.Audit(u.ID, actDiarized, 0, l.EpisodeID, v.ID, l.Device)
	logf("Episode %d (%s): speaker detection redone by %s: version %d", l.EpisodeID, l.Title, who, v.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": v.ID})
}

func (s *Server) storeRedo(ctx context.Context, l identLease, res *JobResult, u *User) (Version, error) {
	if res.Kind != jobDiarize {
		return Version{}, errors.New("expected a speaker detection result")
	}
	// a helper that couldn't use the wanted engine must not count as done
	if want := diarizeOptsFrom(s.st, 0).String(); !strings.HasPrefix(res.DiarizeInfo, want) {
		return Version{}, fmt.Errorf("made with other settings (%s instead of %s)", res.DiarizeInfo, want)
	}
	ep, err := s.st.Episode(l.EpisodeID)
	if err != nil {
		return Version{}, err
	}
	if ep.Status != "done" || !ep.ActiveVersionID.Valid || ep.ActiveVersionID.Int64 != l.VersionID {
		return Version{}, errors.New("the episode was changed in the meantime")
	}
	old, err := s.st.Version(l.VersionID)
	if err != nil {
		return Version{}, err
	}
	v, err := storeDiarizeResult(ctx, s.st, ep, old.ID, res, u.ID, u.Name, l.Device)
	if err == nil {
		dropReplaced(s.st, old, v.ID, s.st.FeedRedo(ep.FeedID))
	}
	return v, err
}

// ---------------------------------------------------------------- on this computer

// redoSkip: versions helpers are at (set by the server).
var redoSkip = func() map[int64]time.Time { return nil }

// redoNext does one episode of a podcast that gets new speakers. did = false:
// none is left. failed remembers what didn't work during this run.
func redoNext(ctx context.Context, st *Store, feedID int64, failed map[int64]time.Time) (did bool, err error) {
	skip := map[int64]time.Time{}
	for v, t := range redoSkip() {
		skip[v] = t
	}
	for v, t := range failed {
		skip[v] = t
	}
	for _, t := range st.redoWaiting(skip) {
		if feedID != 0 && t.FeedID != feedID {
			continue
		}
		old, err := st.Version(t.VersionID)
		if err == nil {
			err = rediarizeVersion(ctx, st, old)
		}
		if err != nil {
			failed[t.VersionID] = time.Now()
			return true, err
		}
		if ep, e := st.Episode(t.EpisodeID); e == nil && ep.ActiveVersionID.Valid {
			dropReplaced(st, old, ep.ActiveVersionID.Int64, t.Mode)
		}
		return true, nil
	}
	return false, nil
}
