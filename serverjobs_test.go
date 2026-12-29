package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testRSS = `<?xml version="1.0"?><rss version="2.0"><channel><title>Show</title>
<item><title>Old one</title><guid>g1</guid><pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><enclosure url="https://x/episode-old.mp3" type="audio/mpeg"/></item>
<item><title>Brand new</title><guid>g2</guid><pubDate>Mon, 12 Jan 2026 10:00:00 GMT</pubDate><enclosure url="https://x/episode-new.mp3" type="audio/mpeg"/></item>
</channel></rss>`

// The real "qs-podscript server" command must start its background jobs. (In
// 0.40.0 - 0.42.0 the renewing of speaker names was started by the local app
// instead, so no server ever did it; the tests only called the function.)
func TestServerCommandRunsItsJobs(t *testing.T) {
	st, ep, ver, _, restore := reidentFixture(t)
	defer restore()
	defer st.Close()
	oldP, w1, w2 := P, reidentFirstWait, feedCheckFirstWait
	P.Audio, P.Images = t.TempDir(), t.TempDir()
	reidentFirstWait, feedCheckFirstWait = 10*time.Millisecond, 10*time.Millisecond
	defer func() { P.Audio, P.Images = oldP.Audio, oldP.Images; reidentFirstWait, feedCheckFirstWait = w1, w2 }()
	if err := os.WriteFile(filepath.Join(P.Audio, "1.m4a"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(testRSS)) }))
	defer feedSrv.Close()
	st.SetSetting("server_reidentify", "1")
	st.db.Exec(`UPDATE feeds SET url=? WHERE id=?`, feedSrv.URL, ep.FeedID)
	st.db.Exec(`UPDATE feed_sources SET url=? WHERE feed_id=?`, feedSrv.URL, ep.FeedID)

	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- cmdServer(ctx, []string{"--listen", "127.0.0.1:0"}) }()
	defer func() { cancel(); <-ended }()

	var status string
	for i := 0; i < 200; i++ {
		st.db.QueryRow(`SELECT status FROM episodes WHERE guid='g2'`).Scan(&status)
		if status != "" && st.IdentStamp(ver) != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if st.IdentStamp(ver) == "" {
		t.Error("the server never looked again at the older episode")
	}
	if status != "new" {
		t.Errorf("new episode in the feed: status %q, want it waiting in the queue", status)
	}
	if h := st.helperWork(); h.Waiting != 1 {
		t.Errorf("waiting for helpers: %d, want 1", h.Waiting)
	}
	if e, _ := st.Episode(ep.ID); e.Status != "done" {
		t.Errorf("the finished episode changed to %q", e.Status)
	}
}

func TestFeedCheckTiming(t *testing.T) {
	st, ep, _, _, restore := reidentFixture(t)
	defer restore()
	defer st.Close()
	var hits atomic.Int32
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if down.Load() {
			http.Error(w, "down", 503)
			return
		}
		w.Write([]byte(testRSS))
	}))
	defer srv.Close()
	st.db.Exec(`UPDATE feeds SET url=? WHERE id=?`, srv.URL, ep.FeedID)
	st.db.Exec(`UPDATE feed_sources SET url=? WHERE feed_id=?`, srv.URL, ep.FeedID)
	tried := map[int64]time.Time{}
	age := func(h time.Duration) {
		st.db.Exec(`UPDATE feed_sources SET last_refresh=?`, time.Now().Add(-h).Unix())
		for id := range tried {
			tried[id] = time.Now().Add(-h)
		}
	}
	step := func(what string, wantAdded int, wantHits int32) {
		t.Helper()
		if n := feedCheckPass(t.Context(), st, tried); n != wantAdded || hits.Load() != wantHits {
			t.Fatalf("%s: %d new, %d requests; want %d, %d", what, n, hits.Load(), wantAdded, wantHits)
		}
	}
	step("never read", 1, 1)
	step("just read", 0, 1)
	tried = map[int64]time.Time{}
	step("just read, server restarted", 0, 1)
	age(2 * time.Hour)
	step("2 h later (every 3 h)", 0, 1)
	age(4 * time.Hour)
	step("4 h later: nothing new, nothing twice", 0, 2)
	age(4 * time.Hour)
	down.Store(true)
	step("feed down", 0, 3)
	step("still down, next tick: not asked again yet", 0, 3)
	age(4 * time.Hour)
	st.SetSetting("feed_check_hours", "0")
	step("switched off", 0, 3)
}

func TestReidentifyMissingTools(t *testing.T) {
	st, _, ver, person, restore := reidentFixture(t)
	defer restore()
	defer st.Close()
	addVoice(t, st, person, ver, 120)
	st.db.Exec(`UPDATE voice_samples SET created_at=?`, time.Now().Add(-7*time.Hour).Unix())
	old := P
	P.Tools, P.Models = t.TempDir(), t.TempDir()
	defer func() { P = old }()
	t.Setenv("PATH", "")
	if fileExists(ffmpegPath()) { // macOS: Homebrew's is found without PATH
		t.Skip("ffmpeg can't be hidden on this computer")
	}
	st.SetSetting("server_reidentify", "1")
	failed := map[int64]time.Time{}
	srv := &Server{st: st, worker: newWorker(st), serverMode: true}
	reidentifyPass(t.Context(), srv, failed)
	if info := srv.reidentSummary(); !strings.Contains(info.Err, "ffmpeg") || info.Waiting != 1 {
		t.Errorf("Setup should say why nothing happens: %+v", info)
	}
	if len(failed) != 0 {
		t.Error("episodes were put aside for a day although only a tool was missing")
	}
	reidentNote(func() { reidentNow.Err = "" })
}

func TestFeedCheckSetup(t *testing.T) {
	st, _, _, _, restore := reidentFixture(t)
	defer restore()
	defer st.Close()
	st.AddUser("admin", "longenough1", roleAdmin)
	srv := &Server{st: st, worker: newWorker(st), serverMode: true}
	if err := srv.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()
	noFollow := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	post := func(c *http.Client, path string, v url.Values) {
		resp, err := c.PostForm(ts.URL+path, v)
		if err != nil && !errors.Is(err, http.ErrUseLastResponse) {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	post(&http.Client{CheckRedirect: noFollow}, "/settings/feed-check", url.Values{"hours": {"0"}})
	if feedCheckHours(st) != 3 {
		t.Fatal("a visitor could change the interval")
	}
	c := &http.Client{Jar: mustJar(t), CheckRedirect: noFollow}
	post(c, "/login", url.Values{"name": {"admin"}, "password": {"longenough1"}})
	post(c, "/settings/feed-check", url.Values{"hours": {"7"}})
	if feedCheckHours(st) != 3 {
		t.Fatal("an interval that isn't offered was saved")
	}
	post(c, "/settings/feed-check", url.Values{"hours": {"6"}})
	if feedCheckHours(st) != 6 {
		t.Fatal("the interval was not saved")
	}
	resp, err := c.Get(ts.URL + "/setup")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b strings.Builder
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	if body := b.String(); !complete(body) || !strings.Contains(body, `value="6" selected`) || !strings.Contains(body, `id="feed-check"`) {
		t.Fatal("the Setup page doesn't show the interval")
	}
}
