package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Checking the podcasts' feeds for new episodes, by itself (server only).
//
// A helpers-only server never runs its own queue, and that was the only thing
// besides the button on the podcast page that read the feeds. So the server
// reads them itself every few hours. New episodes get the status 'new', which
// is "waiting for the helpers' computers" - nothing else has to happen.
// The local app doesn't need this: "Start transcribing" reads the feeds first.

const defaultFeedCheckHours = 3

var (
	feedCheckFirstWait = time.Minute     // after the server starts
	feedCheckTick      = 5 * time.Minute // how often we look whether a podcast is due
)

var feedCheckChoices = []int{0, 1, 3, 6, 12, 24} // hours, 0 = off

func feedCheckHours(st *Store) int {
	if n, err := strconv.Atoi(st.Setting("feed_check_hours", "")); err == nil && n >= 0 && n <= 24 {
		return n
	}
	return defaultFeedCheckHours
}

// feedDue: is it time to read this podcast's feeds again? oldest = when the
// feed that was read longest ago was last read successfully (0 = never), tried
// = our last attempt since the server started, so that a feed that is down is
// asked once per interval and not at every tick.
func feedDue(now, oldest, tried time.Time, every time.Duration) bool {
	return every > 0 && now.Sub(oldest) >= every && now.Sub(tried) >= every
}

func runFeedCheck(ctx context.Context, st *Store) {
	tried := map[int64]time.Time{}
	wait := feedCheckFirstWait
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = feedCheckTick
		feedCheckPass(ctx, st, tried)
	}
}

// feedCheckPass reads the feeds of every podcast that is due; returns the
// number of new episodes.
func feedCheckPass(ctx context.Context, st *Store, tried map[int64]time.Time) (added int) {
	every := time.Duration(feedCheckHours(st)) * time.Hour
	if every == 0 {
		return 0
	}
	feeds, err := st.Feeds()
	if err != nil {
		logf("warning: checking feeds: %v", err)
		return 0
	}
	for _, f := range feeds {
		if ctx.Err() != nil {
			return added
		}
		srcs, err := st.Sources(f.ID)
		if err != nil || len(srcs) == 0 {
			continue
		}
		oldest := srcs[0].LastRefresh
		for _, s := range srcs {
			oldest = min(oldest, s.LastRefresh)
		}
		if !feedDue(time.Now(), time.Unix(oldest, 0), tried[f.ID], every) {
			continue
		}
		tried[f.ID] = time.Now()
		n, _ := refreshPodcast(ctx, st, f) // logs problems and keeps them for the podcast's Feeds tab
		added += n
	}
	if added > 0 {
		logf("Feed check: %d new episode(s) waiting in the queue", added)
	}
	return added
}

// upsertMu: the automatic check and the "Check for new episodes" button must
// not both add the same new episode.
var upsertMu sync.Mutex

// ----------------------------------------------------------------- Setup

type feedCheckInfo struct {
	Hours   int
	Choices []int
	Last    int64 // newest successful read of any feed
	Failing int   // feeds whose last read failed
}

func (s *Server) feedCheckSummary() feedCheckInfo {
	info := feedCheckInfo{Hours: feedCheckHours(s.st), Choices: feedCheckChoices}
	s.st.db.QueryRow(`SELECT COALESCE(MAX(last_refresh),0), COALESCE(SUM(last_error<>''),0) FROM feed_sources`).Scan(&info.Last, &info.Failing)
	return info
}

func (s *Server) handleFeedCheckSettings(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.FormValue("hours"))
	ok := false
	for _, c := range feedCheckChoices {
		ok = ok || c == n
	}
	if err != nil || !ok {
		back(w, r, "/setup#feed-check", "", "Unknown interval.")
		return
	}
	if err := s.st.SetSetting("feed_check_hours", strconv.Itoa(n)); err != nil {
		back(w, r, "/setup#feed-check", "", err.Error())
		return
	}
	if n == 0 {
		back(w, r, "/setup#feed-check", "Saved: the server no longer checks the feeds by itself.", "")
		return
	}
	back(w, r, "/setup#feed-check", fmt.Sprintf("Saved: feeds are checked every %d hour(s).", n), "")
}
