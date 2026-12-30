package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Rebuilding all voice samples from what people assigned by hand.
//
// Until 0.45.0 an assigned passage became a sample as it was, also where
// somebody else talked at the same time, and naming a whole detected voice
// saved a voiceprint of everybody the detection had mixed into it. Both blur a
// person's voiceprint. The rebuild goes through the passages assigned by hand in
// the current versions and takes from each the longest stretch in which nobody
// else talks. Then it compares the samples with each other: one that sounds more
// like somebody else, or like nobody, is marked and no longer used. The
// assignments themselves are not changed.

const (
	sampleConfirmed  = "confirmed"
	sampleDoubtful   = "doubtful" // kept in the list, not used
	sampleOddBelow   = 0.40       // less similar than this to the person's other samples: something is wrong
	rebuildMinPerson = 10.0       // seconds; below that the person keeps the samples there are
)

// longestClean: the longest part of [a, b] outside the given (sorted) stretches.
func longestClean(a, b int64, avoid []interval) (int64, int64) {
	bestA, bestB, at := a, a, a
	for _, r := range avoid {
		if r.b <= at {
			continue
		}
		if r.a >= b {
			break
		}
		if r.a-at > bestB-bestA {
			bestA, bestB = at, r.a
		}
		at = max64(at, r.b)
	}
	if b-at > bestB-bestA {
		bestA, bestB = at, b
	}
	return bestA, bestB
}

type rebuildState struct {
	sync.Mutex
	Running       bool
	Done, Total   int // episodes
	Result, Error string
	At            int64
}

func (r *rebuildState) set(f func()) { r.Lock(); defer r.Unlock(); f() }

type rebuildInfo struct {
	Running       bool
	Done, Total   int
	Result, Error string
	At            int64
}

func (r *rebuildState) info() rebuildInfo {
	r.Lock()
	defer r.Unlock()
	return rebuildInfo{r.Running, r.Done, r.Total, r.Result, r.Error, r.At}
}

// assignedPassages: the clean stretches of a version that were given to a
// person by hand (handPassages). Where assignments overlap, the later one counts.
func assignedPassages(corr, assigned []Correction, overlaps []interval) []VoiceSample {
	clips := markedIntervals(corr, markClip)
	var out []VoiceSample
	for i, c := range assigned {
		pid, ok := labelPerson(c.Label)
		if !ok || markedShare(clips, c.StartMs, c.EndMs) >= 0.5 {
			continue
		}
		avoid := append([]interval(nil), overlaps...)
		for _, later := range assigned[i+1:] {
			if later.EndMs > c.StartMs && later.StartMs < c.EndMs { // same person: that one is a sample of its own
				avoid = append(avoid, interval{later.StartMs, later.EndMs})
			}
		}
		sort.Slice(avoid, func(x, y int) bool { return avoid[x].a < avoid[y].a })
		a, b := longestClean(c.StartMs, c.EndMs, avoid)
		if b-a < sampleMinMs {
			continue
		}
		out = append(out, VoiceSample{PersonID: pid, CorrectionID: c.ID, StartMs: a, EndMs: min64(b, a+sampleMaxMs), CreatedAt: c.CreatedAt})
	}
	return out
}

// markDoubtful finds samples that don't fit the person's others. A few rounds,
// because one bad sample also shifts the average the others are compared with.
func markDoubtful(ss []VoiceSample) (n int) {
	vecs := make([][]float64, len(ss))
	for i := range ss {
		vecs[i] = normalize(ss[i].Vec)
		ss[i].Source = sampleConfirmed
	}
	for round := 0; round < 4; round++ {
		sum, count := map[int64][]float64{}, map[int64]int{}
		for i, s := range ss {
			if s.Source != sampleConfirmed {
				continue
			}
			if sum[s.PersonID] == nil {
				sum[s.PersonID] = make([]float64, len(vecs[i]))
			}
			for k, v := range vecs[i] {
				sum[s.PersonID][k] += v
			}
			count[s.PersonID]++
		}
		var bad []int
		for i, s := range ss {
			if s.Source != sampleConfirmed || count[s.PersonID] < 4 {
				continue // too few to say which one is the odd one
			}
			rest := make([]float64, len(vecs[i]))
			for k, v := range sum[s.PersonID] {
				rest[k] = v - vecs[i][k]
			}
			own, other := cosine(vecs[i], rest), -1.0
			for p, v := range sum {
				if p != s.PersonID && count[p] >= 4 {
					other = max(other, cosine(vecs[i], v))
				}
			}
			if own < sampleOddBelow || other > own+identifyMargin {
				bad = append(bad, i)
			}
		}
		if len(bad) == 0 {
			break
		}
		for _, i := range bad {
			ss[i].Source = sampleDoubtful
			n++
		}
	}
	return n
}

func (s *Server) startRebuildSamples(ctx context.Context) error {
	busy := false
	s.rebuild.set(func() {
		if busy = s.rebuild.Running; !busy {
			s.rebuild.Running, s.rebuild.Done, s.rebuild.Total, s.rebuild.Result, s.rebuild.Error = true, 0, 0, "", ""
		}
	})
	if busy {
		return fmt.Errorf("the voice samples are being rebuilt already")
	}
	go func() {
		logf("Rebuilding all voice samples from the passages assigned by hand")
		res, err := rebuildSamples(ctx, s.st, func(done, total int) {
			s.rebuild.set(func() { s.rebuild.Done, s.rebuild.Total = done, total })
		})
		s.rebuild.set(func() {
			s.rebuild.Running, s.rebuild.At, s.rebuild.Result = false, time.Now().Unix(), res
			if err != nil {
				s.rebuild.Error = err.Error()
			}
		})
		if err != nil {
			logf("Voice samples not rebuilt, the old ones stay: %v", err)
		} else {
			logf("Voice samples rebuilt: %s", res)
		}
	}()
	return nil
}

func rebuildSamples(ctx context.Context, st *Store, progress func(done, total int)) (string, error) {
	if err := voiceTools(ctx); err != nil {
		return "", err
	}
	var lastOld int64
	st.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM voice_samples`).Scan(&lastOld)
	rows, err := st.db.Query(`SELECT v.id FROM episodes e JOIN versions v ON v.id=e.active_version_id
		WHERE v.status='done' AND v.audio_file<>'' AND EXISTS(SELECT 1 FROM corrections c WHERE c.version_id=v.id AND c.auto=0 AND c.kind='range')`)
	if err != nil {
		return "", err
	}
	var vers []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		vers = append(vers, id)
	}
	rows.Close()
	em, err := newEmbedder()
	if err != nil {
		return "", err
	}
	defer em.close()
	var fresh []VoiceSample
	missing := 0
	for i, id := range vers {
		progress(i, len(vers))
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		v, err := st.Version(id)
		if err != nil {
			continue
		}
		file := filepath.Join(P.Audio, v.AudioFile)
		if !fileExists(file) {
			missing++
			continue
		}
		corr, err := st.Corrections(id)
		if err != nil {
			return "", err
		}
		_, _, turns, err := st.LoadResults(id)
		if err != nil {
			return "", err
		}
		extra, _ := st.Overlaps(id)
		for _, p := range assignedPassages(corr, handPassages(st, v), speechOverlaps(turns, extra)) {
			audio, err := decodeAudio(ctx, file, p.StartMs, p.EndMs)
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				logf("   version %d: %v", id, err)
				continue
			}
			if p.Vec = em.embed(audio); p.Vec == nil {
				continue
			}
			p.VersionID, p.Seconds = id, float64(len(audio))/sampleRate
			fresh = append(fresh, p)
		}
	}
	progress(len(vers), len(vers))
	odd := markDoubtful(fresh)
	return st.replaceSamples(fresh, lastOld, odd, missing)
}

// replaceSamples swaps the samples up to id lastOld for the new ones. A person
// for whom too little was found keeps the old ones; so do samples and undone
// assignments of the meantime.
func (s *Store) replaceSamples(fresh []VoiceSample, lastOld int64, odd, missing int) (string, error) {
	secs := map[int64]float64{}
	for _, v := range fresh {
		if v.Source == sampleConfirmed {
			secs[v.PersonID] += v.Seconds
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	people, kept, n := 0, 0, 0
	for _, x := range secs {
		if x >= rebuildMinPerson {
			people++
		}
	}
	for pid, x := range secs {
		if x < rebuildMinPerson {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM voice_samples WHERE person_id=? AND id<=?`, pid, lastOld); err != nil {
			return "", err
		}
	}
	for _, v := range fresh {
		if secs[v.PersonID] < rebuildMinPerson {
			continue
		}
		r, err := tx.Exec(`INSERT INTO voice_samples(person_id,version_id,correction_id,start_ms,end_ms,seconds,source,model,vec,created_at)
			SELECT ?,?,?,?,?,?,?,?,?,? WHERE EXISTS(SELECT 1 FROM corrections WHERE id=?) AND EXISTS(SELECT 1 FROM people WHERE id=?)
				AND NOT EXISTS(SELECT 1 FROM voice_samples WHERE correction_id=? AND id>?)`,
			v.PersonID, v.VersionID, v.CorrectionID, v.StartMs, v.EndMs, v.Seconds, v.Source, embeddingFile, floatsToBlob(v.Vec), v.CreatedAt,
			v.CorrectionID, v.PersonID, v.CorrectionID, lastOld)
		if err != nil {
			return "", err
		}
		c, _ := r.RowsAffected()
		n += int(c)
	}
	tx.QueryRow(`SELECT COUNT(DISTINCT person_id) FROM voice_samples WHERE id<=? AND model=?`, lastOld, embeddingFile).Scan(&kept)
	if people > 0 {
		// new generation: every episode is due for a new look at its names
		if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES('voice_generation',?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, fmt.Sprint(time.Now().Unix())); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	msg := fmt.Sprintf("%d samples for %d people", n, people)
	if odd > 0 {
		msg += fmt.Sprintf(", %d of them don't sound like the person's others and are not used", odd)
	}
	if kept > 0 {
		msg += fmt.Sprintf("; %d people keep their old samples (too few clean passages)", kept)
	}
	if missing > 0 {
		msg += fmt.Sprintf("; %d episodes have no audio copy", missing)
	}
	return msg, nil
}

func (s *Server) handleSamplesRebuild(w http.ResponseWriter, r *http.Request) {
	if r.FormValue("confirm") != "1" {
		back(w, r, "/people#rebuild", "", "Tick the box first.")
		return
	}
	if err := s.startRebuildSamples(context.Background()); err != nil {
		back(w, r, "/people#rebuild", "", err.Error())
		return
	}
	back(w, r, "/people#rebuild", "Started. Reload this page to see how far it is.", "")
}
