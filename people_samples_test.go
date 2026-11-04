package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// personSamplesFixture: one podcast, two episodes/versions, each with a
// two-speaker transcript (cluster 0 = Alice, cluster 1 = Bob). A voice
// sample for Alice covering the middle three words of her line in episode 1.
type personSamplesFixture struct {
	st         *Store
	feed       int64
	ep1, ep2   int64
	v1, v2     int64
	alice, bob int64
	sampleID   int64
}

func newPersonSamplesFixture(t *testing.T) *personSamplesFixture {
	t.Helper()
	old := P.DB
	P.DB = t.TempDir() + "/t.db"
	t.Cleanup(func() { P.DB = old })
	st, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	f := &personSamplesFixture{st: st}
	f.feed, err = st.AddFeed(Feed{URL: "https://x/a.xml", Title: "A Show", Language: "en"})
	if err != nil {
		t.Fatal(err)
	}
	f.alice, _ = st.AddPerson("Alice")
	f.bob, _ = st.AddPerson("Bob")
	refreshPeopleCache(st)

	mk := func(guid, title string, pub int64) (epID, verID int64) {
		if _, err := st.UpsertEpisodes(f.feed, 0, []FeedItem{{GUID: guid, Title: title, PubDate: pub, AudioURL: "https://x/" + guid + ".mp3"}}); err != nil {
			t.Fatal(err)
		}
		st.db.QueryRow(`SELECT id FROM episodes WHERE guid=?`, guid).Scan(&epID)
		verID, err = st.CreateVersion(Version{EpisodeID: epID, WhisperModel: "m", Language: "en"})
		if err != nil {
			t.Fatal(err)
		}
		st.db.Exec(`UPDATE versions SET status='done', audio_file=? WHERE id=?`, guid+".m4a", verID)
		if err := st.FinishEpisode(epID, verID); err != nil {
			t.Fatal(err)
		}
		return epID, verID
	}
	seedLine := func(verID int64, idx int, cluster int, text string) (startMs, endMs int64) {
		words := strings.Fields(text)
		start := int64(idx * 20000)
		end := start + int64(len(words))*500
		st.db.Exec(`INSERT INTO segments(version_id,idx,start_ms,end_ms,text) VALUES(?,?,?,?,?)`, verID, idx, start, end, text)
		for wi, w := range words {
			ws := start + int64(wi)*500
			st.db.Exec(`INSERT INTO tokens(version_id,seg_idx,idx,start_ms,end_ms,text,p) VALUES(?,?,?,?,?,?,?)`,
				verID, idx, wi, ws, ws+450, " "+w, 0.9)
		}
		st.db.Exec(`INSERT INTO turns(version_id,start_ms,end_ms,cluster) VALUES(?,?,?,?)`, verID, start, end, cluster)
		return start, end
	}
	merge := func(verID int64, cluster int, person int64) {
		st.AddCorrectionID(verID, Correction{Kind: "merge", From: cluster, Label: personLabel(person), Auto: true})
	}

	f.ep1, f.v1 = mk("a1", "Episode One", 3000)
	start, _ := seedLine(f.v1, 0, 0, "Hello there everybody welcome back today")
	seedLine(f.v1, 1, 1, "Thanks for having me again")
	merge(f.v1, 0, f.alice)
	merge(f.v1, 1, f.bob)
	// the voice sample covers "there everybody welcome" - the middle 3 of
	// Alice's 6 words ("Hello"=0 "there"=1 "everybody"=2 "welcome"=3 "back"=4
	// "today"=5; word i spans [start+i*500, start+i*500+450])
	sampleStart := start + 1*500     // "there"'s own start
	sampleEnd := start + 3*500 + 450 // "welcome"'s own end
	if err := st.AddVoiceSample(VoiceSample{PersonID: f.alice, VersionID: f.v1, StartMs: sampleStart, EndMs: sampleEnd,
		Seconds: 1.35, Source: "confirmed", Vec: []float32{1, 0}}); err != nil {
		t.Fatal(err)
	}
	st.db.QueryRow(`SELECT id FROM voice_samples WHERE person_id=? AND version_id=?`, f.alice, f.v1).Scan(&f.sampleID)

	f.ep2, f.v2 = mk("a2", "Episode Two", 2000)
	seedLine(f.v2, 0, 0, "Second episode first line here")
	merge(f.v2, 0, f.alice)

	return f
}

func TestSampleSnippetExtractsWords(t *testing.T) {
	f := newPersonSamplesFixture(t)
	samples, err := f.st.VoiceSamples(f.alice)
	if err != nil || len(samples) != 1 {
		t.Fatalf("VoiceSamples: %+v %v", samples, err)
	}
	sm := samples[0]
	if sm.FeedID != f.feed || sm.AudioFile != "a1.m4a" {
		t.Fatalf("sample FeedID/AudioFile wrong: %+v", sm)
	}

	words, err := f.st.sampleSnippet(sm)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(words))
	for i, w := range words {
		got[i] = w.Text
	}
	want := []string{"there", "everybody", "welcome"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("words = %v, want %v", got, want)
	}
	// words from the other speaker's line, or outside the range, must not appear
	for _, w := range got {
		if w == "Hello" || w == "today" || w == "Thanks" {
			t.Fatalf("snippet includes a word outside its range: %v", got)
		}
	}
}

func TestSampleSnippetReflectsTextCorrection(t *testing.T) {
	f := newPersonSamplesFixture(t)
	samples, _ := f.st.VoiceSamples(f.alice)
	sm := samples[0]

	// correct "everybody" -> "folks" within the sample's own range
	if _, err := f.st.AddCorrectionID(f.v1, Correction{Kind: "text", StartMs: sm.StartMs, EndMs: sm.EndMs, Text: "there folks welcome"}); err != nil {
		t.Fatal(err)
	}
	words, err := f.st.sampleSnippet(sm)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(words))
	for i, w := range words {
		got[i] = w.Text
	}
	if strings.Join(got, " ") != "there folks welcome" {
		t.Fatalf("snippet doesn't reflect the text correction: %v", got)
	}
}

func newPeopleTestServer(t *testing.T, f *personSamplesFixture) (*httptest.Server, *http.Client, *http.Client, *http.Client) {
	t.Helper()
	f.st.AddUser("admin", "longenough1", roleAdmin)
	edOK, _ := f.st.AddUser("edok", "longenough2", roleEditor)
	f.st.SetUserPodcasts(edOK, []int64{f.feed})
	f.st.AddUser("ednone", "longenough3", roleEditor) // no podcast rights at all

	srv := &Server{st: f.st, worker: newWorker(f.st), serverMode: true}
	if err := srv.loadTemplates(); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)

	login := func(name, pw string) *http.Client {
		c := &http.Client{Jar: mustJar(t), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.PostForm(ts.URL+"/login", url.Values{"name": {name}, "password": {pw}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("login %s: status %d", name, resp.StatusCode)
		}
		return c
	}
	return ts, login("admin", "longenough1"), login("edok", "longenough2"), login("ednone", "longenough3")
}

func getBody(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPersonPageShowsSnippetsAndGatesEditing(t *testing.T) {
	f := newPersonSamplesFixture(t)
	ts, admin, edOK, edNone := newPeopleTestServer(t, f)
	personURL := ts.URL + "/people/" + strconv.FormatInt(f.alice, 10)

	// admin: sees the snippet text, Play button, Fix-the-text form, Remove button
	code, body := getBody(t, admin, personURL)
	if code != 200 || !complete(body) {
		t.Fatalf("admin view: status %d complete %v", code, complete(body))
	}
	for _, want := range []string{
		"there", "everybody", "welcome", // the snippet's words
		"sample-play", `data-audio="/audio/a1.m4a"`, `data-start="`,
		"Fix the text", `action="/versions/`, "/corrections",
		`name="return" value="/people/` + strconv.FormatInt(f.alice, 10) + "#sample-" + strconv.FormatInt(f.sampleID, 10) + `"`,
		"Remove",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("admin view missing %q", want)
		}
	}
	if strings.Contains(body, "Hello") || strings.Contains(body, "Thanks for having") {
		t.Error("admin view leaked words outside the sample's own range")
	}

	// editor with rights to this podcast: sees Fix the text, but not Remove (not admin)
	code, body = getBody(t, edOK, personURL)
	if code != 200 || !complete(body) {
		t.Fatalf("editor-with-rights view: status %d complete %v", code, complete(body))
	}
	if !strings.Contains(body, "Fix the text") {
		t.Error("editor with podcast rights should see the fix-text form")
	}
	if strings.Contains(body, ">Remove<") {
		t.Error("a non-admin editor should not see the Remove button")
	}

	// editor with NO rights to this podcast: still sees the snippet text (read access),
	// but not the fix-text form (no edit rights for this podcast)
	code, body = getBody(t, edNone, personURL)
	if code != 200 || !complete(body) {
		t.Fatalf("editor-without-rights view: status %d complete %v", code, complete(body))
	}
	if !strings.Contains(body, "everybody") {
		t.Error("an editor with no rights to this podcast should still see the snippet text")
	}
	if strings.Contains(body, "Fix the text") {
		t.Error("an editor with no rights to this podcast should not see the fix-text form")
	}
}

func TestFixTextFormReturnsToPersonPage(t *testing.T) {
	f := newPersonSamplesFixture(t)
	ts, _, edOK, _ := newPeopleTestServer(t, f)

	samples, _ := f.st.VoiceSamples(f.alice)
	sm := samples[0]
	resp, err := edOK.PostForm(ts.URL+"/versions/"+strconv.FormatInt(f.v1, 10)+"/corrections", url.Values{
		"kind":   {"text"},
		"start":  {strconv.FormatInt(sm.StartMs, 10)},
		"end":    {strconv.FormatInt(sm.EndMs, 10)},
		"text":   {"there folks welcome"},
		"return": {"/people/" + strconv.FormatInt(f.alice, 10) + "#sample-" + strconv.FormatInt(f.sampleID, 10)},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	wantLoc := "/people/" + strconv.FormatInt(f.alice, 10) + "#sample-" + strconv.FormatInt(f.sampleID, 10)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != wantLoc {
		t.Fatalf("status %d location %q, want %q", resp.StatusCode, resp.Header.Get("Location"), wantLoc)
	}

	// the correction really was saved
	words, err := f.st.sampleSnippet(sm)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(words))
	for i, w := range words {
		got[i] = w.Text
	}
	if strings.Join(got, " ") != "there folks welcome" {
		t.Fatalf("correction via the person-page form didn't take effect: %v", got)
	}
}

// TestCorrectionRedirectUnchangedWithoutReturn is the regression check that
// matters most here: the episode page's own forms never send "return", so
// this proves the main editing flow still redirects exactly as before.
func TestCorrectionRedirectUnchangedWithoutReturn(t *testing.T) {
	f := newPersonSamplesFixture(t)
	ts, _, edOK, _ := newPeopleTestServer(t, f)
	samples, _ := f.st.VoiceSamples(f.alice)
	sm := samples[0]

	resp, err := edOK.PostForm(ts.URL+"/versions/"+strconv.FormatInt(f.v1, 10)+"/corrections", url.Values{
		"kind":  {"text"},
		"start": {strconv.FormatInt(sm.StartMs, 10)},
		"end":   {strconv.FormatInt(sm.EndMs, 10)},
		"text":  {"there everybody welcome"},
		// no "return" field at all - exactly what episode.html's form sends
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	wantLoc := "/episodes/" + strconv.FormatInt(f.ep1, 10) + "?v=" + strconv.FormatInt(f.v1, 10) +
		"#at" + strconv.FormatInt(sm.StartMs, 10)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != wantLoc {
		t.Fatalf("status %d location %q, want %q (unchanged default behaviour)", resp.StatusCode, resp.Header.Get("Location"), wantLoc)
	}
}

// a "return" that isn't a safe relative path must be ignored, not followed -
// otherwise this would be an open redirect
func TestCorrectionReturnMustBeSafeRelativePath(t *testing.T) {
	f := newPersonSamplesFixture(t)
	ts, _, edOK, _ := newPeopleTestServer(t, f)
	samples, _ := f.st.VoiceSamples(f.alice)
	sm := samples[0]

	for _, bad := range []string{"https://evil.example/x", "//evil.example/x", "not-a-path"} {
		resp, err := edOK.PostForm(ts.URL+"/versions/"+strconv.FormatInt(f.v1, 10)+"/corrections", url.Values{
			"kind": {"text"}, "start": {strconv.FormatInt(sm.StartMs, 10)}, "end": {strconv.FormatInt(sm.EndMs, 10)},
			"text": {"there everybody welcome"}, "return": {bad},
		})
		if err != nil {
			t.Fatal(err)
		}
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		if strings.HasPrefix(loc, "https://evil.example") || strings.HasPrefix(loc, "//evil.example") {
			t.Fatalf("unsafe return %q was followed: redirected to %q", bad, loc)
		}
	}
}
