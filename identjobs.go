package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Looking again at older episodes on the helpers' computers (which episodes and
// why: reident.go).
//
// A helper that asks for work gets such an episode only when no new or queued
// episode is waiting. It fetches the server's audio copy and computes the
// voiceprint of every speaker turn - that is the slow part. The server then
// compares them with the people it knows and writes the names, so hand-made
// names, rosters and the voice data itself never leave it.
//
// The episode stays "done" and readable all the time. That's why the reservation
// is not the episodes.lease_* one: it is only kept in memory. After a restart
// of the server the helper's result is refused and the episode comes up again.

const (
	jobIdentify       = "identify"
	minIdentifyWorker = "0.44.0"         // workers that understand these jobs
	identLeaseTime    = 40 * time.Minute // helpers report every 10 minutes
)

// turnSpan is a stretch of speech to make a voiceprint of.
type turnSpan struct {
	StartMs int64 `json:"a"`
	EndMs   int64 `json:"b"`
}

type turnVector struct {
	turnSpan
	Vec []float32 `json:"v"`
}

type identLease struct {
	Kind                         string // jobIdentify, or jobDiarize for redoing a podcast (redo.go)
	EpisodeID, VersionID, UserID int64
	Title, User, Device          string
	Spans                        int
	Since, Expires               time.Time
}

// identJobs: what helpers are renewing right now, and what failed lately.
type identJobs struct {
	mu     sync.Mutex
	leases map[string]*identLease // by hash of the lease
	failed map[int64]time.Time    // by version
}

// skip: versions nobody should start now (being done, or failed lately).
func (j *identJobs) skip() map[int64]time.Time {
	j.mu.Lock()
	defer j.mu.Unlock()
	m := map[int64]time.Time{}
	for v, t := range j.failed {
		m[v] = t
	}
	for h, l := range j.leases {
		if time.Now().After(l.Expires) {
			delete(j.leases, h)
			continue
		}
		m[l.VersionID] = time.Now()
	}
	return m
}

func (j *identJobs) get(lease string, userID int64) (identLease, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	l := j.leases[tokenHash(lease)]
	if l == nil || l.UserID != userID || time.Now().After(l.Expires) {
		return identLease{}, false
	}
	return *l, true
}

func (j *identJobs) extend(lease string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if l := j.leases[tokenHash(lease)]; l != nil {
		l.Expires = time.Now().Add(identLeaseTime)
	}
}

func (j *identJobs) add(lease string, l identLease) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.leases == nil {
		j.leases = map[string]*identLease{}
	}
	j.leases[tokenHash(lease)] = &l
}

func (j *identJobs) end(lease string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.leases, tokenHash(lease))
}

func (j *identJobs) fail(versionID int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed == nil {
		j.failed = map[int64]time.Time{}
	}
	j.failed[versionID] = time.Now()
}

// list: for the "Helpers' work" page.
func (j *identJobs) list() []identLease {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []identLease
	for _, l := range j.leases {
		if time.Now().Before(l.Expires) {
			out = append(out, *l)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Since.Before(out[b].Since) })
	return out
}

// ---------------------------------------------------------------- server: handing out

var identClaimMu sync.Mutex // two helpers asking at once must not get the same episode

// claimIdentify picks the next older episode for a helper. note: why there is
// none although some are waiting (shown in the helper's log).
func (s *Server) claimIdentify(ctx context.Context, u *User, device, workerVersion string) (job *Job, note string, err error) {
	if !helpersReidentifyOn(s.st) || !versionAtLeast(workerVersion, minIdentifyWorker) {
		return nil, "", nil
	}
	identClaimMu.Lock()
	defer identClaimMu.Unlock()
	skip := s.idents.skip()
	if v := reidentBusyWith(); v != 0 {
		skip[v] = time.Now() // the server itself is at it
	}
	for _, t := range s.st.redoWaiting(nil) {
		skip[t.VersionID] = time.Now() // gets new speakers first, and names with them
	}
	todo, err := s.st.staleIdent(skip)
	if err != nil || len(todo) == 0 {
		return nil, "", err
	}
	if left := reidentQuiet - time.Since(s.st.lastVoiceChange()); left > 0 {
		return nil, fmt.Sprintf("%d older episode(s) are waiting for new speaker names, but somebody confirmed a voice recently: they can be done in about %d hour(s)",
			len(todo), int(left/time.Hour)+1), nil
	}
	began := time.Now()
	for _, t := range todo {
		if ctx.Err() != nil || time.Since(began) > 10*time.Second { // the helper waits for the answer
			return nil, "", nil
		}
		v, err := s.st.Version(t.VersionID)
		if err != nil || !fileExists(filepath.Join(P.Audio, v.AudioFile)) {
			s.idents.fail(t.VersionID)
			continue
		}
		spans, err := identSpans(s.st, v)
		if err != nil {
			s.idents.fail(t.VersionID)
			continue
		}
		if len(spans) == 0 { // no known voices, or everything named by hand: nothing to compute
			if _, err := identifyFromVectors(s.st, v, nil); err != nil {
				s.idents.fail(t.VersionID)
			}
			continue
		}
		b := make([]byte, 24)
		rand.Read(b)
		lease := base64.RawURLEncoding.EncodeToString(b)
		ep, err := s.st.Episode(t.EpisodeID)
		if err != nil {
			return nil, "", err
		}
		f, err := s.st.Feed(ep.FeedID)
		if err != nil {
			return nil, "", err
		}
		s.idents.add(lease, identLease{Kind: jobIdentify, EpisodeID: ep.ID, VersionID: v.ID, UserID: u.ID, Title: ep.Title, User: u.Name, Device: device,
			Spans: len(spans), Since: time.Now(), Expires: time.Now().Add(identLeaseTime)})
		return &Job{Lease: lease, EpisodeID: ep.ID, Title: ep.Title, Podcast: f.Title, Kind: jobIdentify, SourceVersion: v.ID,
			AudioURL: "/audio/" + v.AudioFile, VoiceModel: embeddingFile, Spans: spans}, "", nil
	}
	return nil, "", nil
}

// identSpans: the stretches of a version that need a voiceprint (none when no
// voices are known).
func identSpans(st *Store, v Version) ([]turnSpan, error) {
	ep, err := st.Episode(v.EpisodeID)
	if err != nil {
		return nil, err
	}
	refs, err := personRefs(st, ep.FeedID, ep.ID)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	_, _, turns, err := st.LoadResults(v.ID)
	if err != nil {
		return nil, err
	}
	corr, err := st.Corrections(v.ID)
	if err != nil {
		return nil, err
	}
	extra, _ := st.Overlaps(v.ID)
	var out []turnSpan
	for i, need := range turnsToCompare(turns, corr, extra) {
		if need {
			out = append(out, spanOf(turns[i]))
		}
	}
	return out, nil
}

// identifyFromVectors names the turns of a version with voiceprints that were
// computed elsewhere.
func identifyFromVectors(st *Store, v Version, vecs []turnVector) (identifyResult, error) {
	bySpan := make(map[turnSpan][]float32, len(vecs))
	for _, x := range vecs {
		bySpan[x.turnSpan] = x.Vec
	}
	return identifyWith(context.Background(), st, v, func([]Turn) (func(Turn) []float32, func(), error) {
		return func(t Turn) []float32 { return bySpan[spanOf(t)] }, func() {}, nil
	})
}

// ---------------------------------------------------------------- server: result

func (s *Server) handleIdentResult(w http.ResponseWriter, r *http.Request, u *User, lease string, l identLease) {
	res, err := readIdentResult(r)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	who := whoOn(u.Name, l.Device)
	out, err := s.storeIdentResult(l, res)
	s.idents.end(lease)
	if err != nil {
		s.identFailed(l, who, err.Error())
		apiError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	reidentNote(func() { reidentNow.Done++; reidentNow.Last = time.Now(); reidentNow.Err = "" })
	s.st.Audit(u.ID, actIdentify, 0, l.EpisodeID, l.VersionID, l.Device)
	logf("Episode %d (%s): speaker names renewed with the help of %s: %s", l.EpisodeID, l.Title, who, out)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": l.VersionID})
}

func readIdentResult(r *http.Request) (*JobResult, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, errors.New("expected multipart upload")
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return nil, errors.New("result missing")
		}
		if err != nil {
			return nil, fmt.Errorf("upload broken: %w", err)
		}
		if part.FormName() != "result" {
			continue
		}
		res := &JobResult{}
		if err := json.NewDecoder(io.LimitReader(part, 128<<20)).Decode(res); err != nil {
			return nil, fmt.Errorf("result unreadable: %w", err)
		}
		return res, nil
	}
}

func (s *Server) storeIdentResult(l identLease, res *JobResult) (identifyResult, error) {
	var none identifyResult
	if res.Kind != jobIdentify {
		return none, errors.New("expected voiceprints")
	}
	v, err := s.st.Version(l.VersionID)
	if err != nil || v.Status != "done" {
		return none, errors.New("this version of the episode is gone")
	}
	ep, err := s.st.Episode(l.EpisodeID)
	if err != nil {
		return none, err
	}
	refs, err := personRefs(s.st, ep.FeedID, ep.ID)
	if err != nil {
		return none, err
	}
	if !vectorsFit(refs, res.Vectors) {
		return none, errors.New("the voiceprints don't fit this server's")
	}
	// fewer than half: the helper had other or broken audio - keep the names we have
	if len(res.Vectors)*2 < l.Spans {
		return none, fmt.Errorf("only %d of %d voiceprints arrived", len(res.Vectors), l.Spans)
	}
	return identifyFromVectors(s.st, v, res.Vectors)
}

func vectorsFit(refs []personRef, vecs []turnVector) bool {
	for _, x := range vecs {
		if len(refs) > 0 && len(x.Vec) != len(refs[0].centroid) {
			return false
		}
	}
	return true
}

// identifyResultOf names the speakers of a version a helper just made: with the
// voiceprints it sent along, or (older helpers) by computing them here.
func identifyResultOf(ctx context.Context, st *Store, v *Version, vecs []turnVector) {
	if ep, err := st.Episode(v.EpisodeID); err == nil && len(vecs) > 0 {
		if refs, err := personRefs(st, ep.FeedID, ep.ID); err == nil && vectorsFit(refs, vecs) {
			res, err := identifyFromVectors(st, *v, vecs)
			if err != nil {
				logf("   warning: speaker identification failed: %v", err)
			} else if res.PeopleKnown > 0 {
				logf("   identified: %s", res)
			}
			return
		}
	}
	if v.AudioFile != "" && fileExists(embeddingModelPath()) {
		runIdentify(ctx, st, v, nil)
	}
}

// turnVectors: the voiceprints of all turns that can be compared, sent along
// with new speaker detections so the server doesn't have to compute them.
func turnVectors(ctx context.Context, samples []float32, turns []Turn, overlaps []turnSpan) []turnVector {
	if err := voiceTools(ctx); err != nil {
		return nil
	}
	em, err := newEmbedder()
	if err != nil {
		return nil
	}
	defer em.close()
	var out []turnVector
	for i, need := range turnsToCompare(turns, nil, overlaps) {
		if ctx.Err() != nil {
			return nil
		}
		if i%20 == 0 {
			setStage("Comparing voices", i*100/len(turns))
		}
		if need {
			if v := em.embedSpan(samples, spanOf(turns[i])); v != nil {
				out = append(out, turnVector{spanOf(turns[i]), v})
			}
		}
	}
	return out
}

func (s *Server) identFailed(l identLease, who, msg string) {
	s.idents.fail(l.VersionID)
	reidentNote(func() { reidentNow.Err = fmt.Sprintf("%s (%s): %s", l.Title, who, msg) })
	logf("Episode %d (%s): speaker names not renewed – %s: %s", l.EpisodeID, l.Title, who, msg)
}

// ---------------------------------------------------------------- helper's computer

// identifyJob computes the voiceprints the server asked for.
func identifyJob(ctx context.Context, c remoteConf, job *Job, work string) (*JobResult, error) {
	if job.VoiceModel != embeddingFile {
		return nil, fmt.Errorf("the server uses another voiceprint model (%s) - please update QS-PodScript", job.VoiceModel)
	}
	if !strings.HasPrefix(job.AudioURL, "/audio/") {
		return nil, fmt.Errorf("unexpected audio address %q", job.AudioURL)
	}
	if err := voiceTools(ctx); err != nil {
		return nil, err
	}
	t0 := time.Now()
	src := filepath.Join(work, "source"+audioExt(job.AudioURL))
	if err := downloadFile(ctx, strings.TrimRight(c.URL, "/")+job.AudioURL, src, "audio copy from the server"); err != nil {
		return nil, err
	}
	setStage("Loading audio", -1)
	samples, err := decodeAudio(ctx, src, 0, 0)
	if err != nil {
		return nil, err
	}
	em, err := newEmbedder()
	if err != nil {
		return nil, err
	}
	defer em.close()
	res := &JobResult{Kind: jobIdentify, AppVersion: version, AudioSeconds: float64(len(samples)) / sampleRate}
	for i, sp := range job.Spans {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if i%20 == 0 {
			setStage("Comparing voices", i*100/len(job.Spans))
		}
		if vec := em.embedSpan(samples, sp); vec != nil {
			res.Vectors = append(res.Vectors, turnVector{sp, vec})
		}
	}
	logf("   %d voiceprints in %s", len(res.Vectors), time.Since(t0).Round(time.Second))
	return res, nil
}
