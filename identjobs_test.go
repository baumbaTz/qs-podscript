package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// a server with one finished episode that is due, and a connected helper
func identServer(t *testing.T) (st *Store, srv *Server, c remoteConf, ep Episode, ver, person int64) {
	t.Helper()
	st, ep, ver, person, restore := reidentFixture(t)
	old := P
	P.Audio, P.Work = t.TempDir(), t.TempDir()
	t.Cleanup(func() { st.Close(); P = old; restore() })
	os.WriteFile(filepath.Join(P.Audio, "1.m4a"), []byte("x"), 0o644)
	addVoice(t, st, person, ver, 120)
	st.db.Exec(`UPDATE voice_samples SET created_at=?`, time.Now().Add(-7*time.Hour).Unix())
	for _, x := range [][3]int64{{0, 5000, 0}, {6000, 36000, 1}, {40000, 40500, 0}} { // last one: too short
		if _, err := st.db.Exec(`INSERT INTO turns(version_id,start_ms,end_ms,cluster) VALUES(?,?,?,?)`, ver, x[0], x[1], x[2]); err != nil {
			t.Fatal(err)
		}
	}
	uid, err := st.AddUser("helper", "longenough1", roleEditor)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := st.NewAPIToken(uid, "pc")
	srv = &Server{st: st, worker: newWorker(st), serverMode: true}
	if err := srv.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)
	return st, srv, remoteConf{URL: ts.URL, Token: tok}, ep, ver, person
}

func claimFrom(t *testing.T, c remoteConf, body any) (*Job, string) {
	t.Helper()
	var out struct {
		Job  *Job
		Note string
	}
	if err := apiCall(context.Background(), c, http.MethodPost, "/api/v1/work/claim", body, &out); err != nil {
		t.Fatal(err)
	}
	return out.Job, out.Note
}

func TestHelperRenewsNames(t *testing.T) {
	st, srv, c, ep, ver, person := identServer(t)
	none := map[string]string{}
	hand, _ := st.AddCorrectionID(ver, Correction{Kind: "range", StartMs: 100, EndMs: 900, Label: personLabel(77)})
	st.AddCorrectionID(ver, Correction{Kind: "range", StartMs: 0, EndMs: 5000, Label: personLabel(99), Auto: true}) // wrong old name

	// a new episode always goes first
	st.UpsertEpisodes(ep.FeedID, 0, []FeedItem{{GUID: "g2", Title: "New", PubDate: 2000, AudioURL: "https://x/2.mp3"}})
	if j, _ := claimFrom(t, c, none); j == nil || j.Kind != "" || j.Title != "New" {
		t.Fatalf("the new episode should come first, got %+v", j)
	}
	// asking for one podcast or episode never gives other work
	if j, _ := claimFrom(t, c, claimFilter{FeedID: ep.FeedID}); j != nil {
		t.Fatalf("a claim for one podcast got %+v", j)
	}

	j, _ := claimFrom(t, c, none)
	if j == nil || j.Kind != jobIdentify || j.SourceVersion != ver || j.AudioURL != "/audio/1.m4a" || j.VoiceModel != embeddingFile {
		t.Fatalf("expected the older episode, got %+v", j)
	}
	if len(j.Spans) != 2 || j.Spans[1] != (turnSpan{6000, 26000}) {
		t.Fatalf("spans: %+v (want two, the long one cut to 20 s)", j.Spans)
	}
	if j2, _ := claimFrom(t, c, none); j2 != nil {
		t.Fatal("the same episode was handed out twice")
	}
	if e, _ := st.Episode(ep.ID); e.Status != "done" {
		t.Fatalf("the episode is %q while a helper looks at it, want done", e.Status)
	}
	if err := apiCall(context.Background(), c, http.MethodPost, "/api/v1/work/"+j.Lease+"/progress", none, nil); err != nil {
		t.Fatal("still working:", err)
	}
	if l := srv.idents.list(); len(l) != 1 || l[0].Device != "pc" {
		t.Fatalf("list for the work page: %+v", l)
	}

	res := &JobResult{Kind: jobIdentify, Vectors: []turnVector{{j.Spans[0], []float32{1, 0}}, {j.Spans[1], []float32{0, 1}}}}
	if err := uploadResult(context.Background(), c, j.Lease, res, ""); err != nil {
		t.Fatal(err)
	}
	cs, _ := st.Corrections(ver)
	var auto, kept int
	for _, x := range cs {
		if x.ID == hand {
			kept++
		}
		if x.Auto {
			auto++
			// the voice at 0-5 s is Alice; its short bit at 40 s follows that; the other voice stays unnamed
			if x.Label != personLabel(person) || (x.StartMs != 0 && x.StartMs != 40000) {
				t.Errorf("unexpected name %+v", x)
			}
		}
	}
	if auto != 2 || kept != 1 {
		t.Fatalf("%d automatic names, hand-made kept: %v; %+v", auto, kept == 1, cs)
	}
	if j, _ := claimFrom(t, c, none); j != nil {
		t.Fatal("a renewed episode is handed out again")
	}
	if uploadResult(context.Background(), c, j.Lease, res, "") == nil {
		t.Fatal("the same result was accepted twice")
	}
}

func TestHelperRenewRefusals(t *testing.T) {
	st, srv, c, ep, ver, person := identServer(t)
	none := map[string]string{}

	st.SetSetting("helpers_reidentify", "0")
	if j, _ := claimFrom(t, c, none); j != nil {
		t.Fatal("handed out although switched off")
	}
	st.SetSetting("helpers_reidentify", "1")

	// older app
	u := &User{ID: 1, Name: "helper"}
	if j, _, _ := srv.claimIdentify(t.Context(), u, "pc", "0.43.0"); j != nil {
		t.Fatal("an app that doesn't know this work got it")
	}

	// somebody is still checking voices
	st.db.Exec(`UPDATE voice_samples SET created_at=?`, time.Now().Unix())
	if j, note := claimFrom(t, c, none); j != nil || !strings.Contains(note, "about 6 hour") {
		t.Fatalf("during a checking session: job %+v, note %q", j, note)
	}
	st.db.Exec(`UPDATE voice_samples SET created_at=?`, time.Now().Add(-7*time.Hour).Unix())

	// too few or foreign voiceprints: refused, the old names stay, not at once again
	for _, vecs := range [][]turnVector{nil, {{turnSpan{0, 5000}, []float32{1, 0, 0}}, {turnSpan{6000, 26000}, []float32{1, 0, 0}}}} {
		srv.idents = identJobs{}
		st.AddCorrectionID(ver, Correction{Kind: "range", StartMs: 0, EndMs: 5000, Label: personLabel(person), Auto: true})
		before, _ := st.Corrections(ver)
		j, _ := claimFrom(t, c, none)
		if j == nil {
			t.Fatal("nothing handed out")
		}
		if uploadResult(context.Background(), c, j.Lease, &JobResult{Kind: jobIdentify, Vectors: vecs}, "") == nil {
			t.Fatal("a broken result was accepted")
		}
		if after, _ := st.Corrections(ver); len(after) != len(before) {
			t.Fatal("a broken result changed the names")
		}
		if j, _ := claimFrom(t, c, none); j != nil {
			t.Fatal("handed out again right after it failed")
		}
	}

	// the helper reports a failure
	srv.idents = identJobs{}
	j, _ := claimFrom(t, c, none)
	apiCall(context.Background(), c, http.MethodPost, "/api/v1/work/"+j.Lease+"/fail", map[string]string{"error": "no disk"}, nil)
	if i := srv.reidentSummary(); !strings.Contains(i.Err, "no disk") || len(i.AtHelpers) != 0 {
		t.Fatalf("after a failure: %+v", i)
	}
	if e, _ := st.Episode(ep.ID); e.Status != "done" || e.Error != "" {
		t.Fatalf("a failed look changed the episode: %q %q", e.Status, e.Error)
	}
	reidentNote(func() { reidentNow.Err = "" })
}

// by default the server itself leaves older episodes alone
func TestServerDoesNotRenewByItself(t *testing.T) {
	st, srv, _, _, ver, _ := identServer(t)
	st.SetSetting("auto_reidentify", "1") // from 0.43.0
	st.db.Exec(`DELETE FROM voice_samples`)
	reidentifyPass(t.Context(), srv, map[int64]time.Time{})
	if st.IdentStamp(ver) != "" {
		t.Fatal("the server looked at an older episode although it isn't switched on")
	}
	st.SetSetting("server_reidentify", "1")
	reidentifyPass(t.Context(), srv, map[int64]time.Time{})
	if st.IdentStamp(ver) == "" {
		t.Fatal("switched on, but nothing happened")
	}
}
