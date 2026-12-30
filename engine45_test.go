package main

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
)

func smoothText(text, who string, hard map[int]bool) string {
	var s smoother
	for i, w := range strings.Fields(text) {
		s.add(w, int64(i)*300, int64(i)*300+300, int(who[i]-'a'), hard[i])
	}
	out := ""
	for _, l := range s.labels() {
		out += string(rune('a' + l))
	}
	return out
}

func TestSmoothing(t *testing.T) {
	for _, c := range []struct{ name, text, in, want string }{
		{"stray word in a sentence", "we went to the very old house.", "aaabaaa", "aaaaaaa"},
		{"change one word too late", "that is it. So what now then?", "aaaabbb", "aaabbbb"},
		{"a short answer stays", "is that so? Yes. And then we left.", "aaabaaaa", "aaabaaaa"},
		{"a real interruption stays", "i think that we no no wait stop it should do it", "aaaabbbbaaaa"[:12], "aaaabbbbaaaa"},
	} {
		if got := smoothText(c.text, c.in, nil); got != c.want {
			t.Errorf("%s: %s -> %s, want %s", c.name, c.in, got, c.want)
		}
	}
	if got := smoothText("we went to the old house.", "aabaaa", map[int]bool{2: true}); got != "aabaaa" {
		t.Errorf("a word assigned by hand was changed: %s", got)
	}
}

func TestNemotronTurns(t *testing.T) {
	p := make([][nemotronMaxVoice]float32, 200)
	talk := func(v, a, b int, x float32) {
		for i := a; i < b; i++ {
			p[i][v] = x
		}
	}
	talk(3, 0, 100, 0.95)
	talk(5, 40, 42, 0.99) // a flicker
	talk(5, 90, 180, 0.9) // both 90-100, then only 5
	turns, over := nemotronTurns(p)
	if len(turns) != 2 || turns[0].Cluster != 3 || turns[1].Cluster != 5 || turns[0].StartMs != 0 || turns[1].EndMs != 180*80 {
		t.Fatalf("turns %+v", turns)
	}
	if turns[0].EndMs != turns[1].StartMs || turns[0].EndMs < 90*80 || turns[0].EndMs > 101*80 {
		t.Fatalf("change at %d", turns[0].EndMs)
	}
	if len(over) != 2 || over[1] != (turnSpan{90 * 80, 100 * 80}) {
		t.Fatalf("overlaps %+v", over)
	}
	if a, b := nemotronTurns(nil); a != nil || b != nil {
		t.Fatal("no audio")
	}
}

func TestFFT(t *testing.T) {
	x := make([]complex128, 512)
	for i := range x {
		x[i] = complex(math.Cos(2*math.Pi*37*float64(i)/512), 0)
	}
	fft(x)
	for i, v := range x {
		want := 0.0
		if i == 37 || i == 512-37 {
			want = 256
		}
		if math.Abs(real(v)-want) > 1e-6 || math.Abs(imag(v)) > 1e-6 {
			t.Fatalf("bin %d: %v", i, v)
		}
	}
}

func TestAssignedPassages(t *testing.T) {
	alice, bob := personLabel(1), personLabel(2)
	hand := []Correction{
		{ID: 1, Kind: "range", StartMs: 0, EndMs: 20000, Label: alice},
		{ID: 3, Kind: "range", StartMs: 12000, EndMs: 16000, Label: bob}, // later: taken out of the first
		{ID: 4, Kind: "range", StartMs: 40000, EndMs: 44000, Label: alice},
	}
	got := assignedPassages(nil, hand, []interval{{2000, 3000}, {41000, 43500}})
	if len(got) != 2 || got[0].CorrectionID != 1 || got[0].StartMs != 3000 || got[0].EndMs != 12000 || got[1].CorrectionID != 3 || got[1].PersonID != 2 {
		t.Fatalf("%+v", got)
	}
}

func TestMarkDoubtful(t *testing.T) {
	var ss []VoiceSample
	add := func(p int64, v ...float32) { ss = append(ss, VoiceSample{PersonID: p, Vec: v}) }
	for i := 0; i < 6; i++ {
		add(1, 1, 0.1*float32(i%3), 0)
		add(2, 0.1*float32(i%3), 1, 0)
	}
	add(1, 0.05, 1, 0) // Bob's voice among Alice's samples
	add(3, 0, 0, 1)    // the only one of somebody
	if n := markDoubtful(ss); n != 1 || ss[12].Source != sampleDoubtful || ss[13].Source != sampleConfirmed {
		t.Fatalf("%d marked: %+v", n, ss)
	}
}

func TestReplaceSamples(t *testing.T) {
	st, _, ver, alice, restore := reidentFixture(t)
	defer restore()
	defer st.Close()
	bob, _ := st.AddPerson("Bob")
	addVoice(t, st, alice, ver, 50)
	addVoice(t, st, bob, ver, 40)
	var last int64
	st.db.QueryRow(`SELECT MAX(id) FROM voice_samples`).Scan(&last)
	c1, _ := st.AddCorrectionID(ver, Correction{Kind: "range", StartMs: 0, EndMs: 20000, Label: personLabel(alice)})
	c2, _ := st.AddCorrectionID(ver, Correction{Kind: "range", StartMs: 30000, EndMs: 33000, Label: personLabel(bob)})
	c3, _ := st.AddCorrectionID(ver, Correction{Kind: "range", StartMs: 40000, EndMs: 49000, Label: personLabel(alice)})
	ep, _ := st.Episode(1)
	before, _ := st.identStamp(ep)
	st.SetIdentStamp(ver, before)
	fresh := []VoiceSample{
		{PersonID: alice, VersionID: ver, CorrectionID: c1, EndMs: 20000, Seconds: 50, Source: sampleConfirmed, Vec: []float32{1, 0}},
		{PersonID: alice, VersionID: ver, CorrectionID: 99999, EndMs: 9000, Seconds: 9, Source: sampleConfirmed, Vec: []float32{1, 0}}, // undone meanwhile
		{PersonID: alice, VersionID: ver, CorrectionID: c3, EndMs: 9000, Seconds: 300, Source: sampleDoubtful, Vec: []float32{0, 1}},
		{PersonID: bob, VersionID: ver, CorrectionID: c2, EndMs: 3000, Seconds: 3, Source: sampleConfirmed, Vec: []float32{0, 1}}, // too little
	}
	msg, err := st.replaceSamples(fresh, last, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := st.VoiceSamples(alice)
	b, _ := st.VoiceSamples(bob)
	if len(a) != 2 || a[0].ID <= last || len(b) != 1 || b[0].ID > last || !strings.Contains(msg, "1 people keep") {
		t.Fatalf("alice %d bob %d: %s", len(a), len(b), msg)
	}
	if sec, _ := st.voiceSeconds(); sec[alice] != 50 {
		t.Fatalf("a doubtful sample counts: %v", sec)
	}
	if refs, _ := personRefs(st, 1, 1); len(refs) != 2 || refs[0].centroid[1] != 0 {
		t.Fatalf("a doubtful sample is used: %+v", refs)
	}
	// same seconds as before, but every episode is due again
	if l, _ := st.staleIdent(nil); len(l) != 1 {
		t.Fatal("rebuilding the samples didn't make the episode due")
	}
	now, _ := st.identStamp(ep)
	st.SetIdentStamp(ver, now)
	if l, _ := st.staleIdent(nil); len(l) != 0 {
		t.Fatal("still due after the new look")
	}
}

func TestRedoPodcast(t *testing.T) {
	st, srv, c, ep, ver, person := identServer(t)
	none := map[string]string{}
	st.SetSetting("diarize_model", nemotronKey)
	st.SaveTranscription(ver, []Segment{{0, 0, 5000, "hello there"}}, []Token{{0, 0, 0, 500, " hello", 1}, {0, 1, 600, 900, " there", 1}})
	st.db.Exec(`UPDATE versions SET diarize_info='titanet-large, step 1.0s, threshold 0.96', audio_seconds=60 WHERE id=?`, ver)
	if i := srv.redoSummary(ep.FeedID); i.Left != 1 || i.Total != 1 || i.Mode != redoOff {
		t.Fatalf("%+v", i)
	}
	if j, _ := claimFrom(t, c, none); j == nil || j.Kind != jobIdentify {
		t.Fatalf("not switched on, got %+v", j)
	}
	srv.idents = identJobs{}
	st.SetFeedRedo(ep.FeedID, redoReplace)
	u := &User{ID: 1, Name: "helper"}
	if j, _ := srv.claimRedo(u, "pc", "0.44.0"); j != nil {
		t.Fatal("an app without the engine got the work")
	}
	j, _ := claimFrom(t, c, none)
	if j == nil || j.Kind != jobDiarize || j.Diarize.Model != nemotronKey || j.SourceVersion != ver {
		t.Fatalf("%+v", j)
	}
	if j2, _ := claimFrom(t, c, none); j2 != nil {
		t.Fatalf("other work for the same episode: %+v", j2)
	}
	if e, _ := st.Episode(ep.ID); e.Status != "done" {
		t.Fatal("the episode isn't readable meanwhile")
	}
	res := &JobResult{Kind: jobDiarize, AudioSeconds: 60, NumClusters: 2, DiarizeInfo: "resnet34, step 1.0s, threshold 0.50",
		Turns: []Turn{{0, 5000, 0}, {5000, 9000, 1}}, Overlaps: []turnSpan{{4800, 5200}},
		Vectors: []turnVector{{turnSpan{0, 5000}, []float32{1, 0}}, {turnSpan{5000, 9000}, []float32{0, 1}}}}
	if uploadResult(context.Background(), c, j.Lease, res, "") == nil {
		t.Fatal("a result of another engine was accepted")
	}
	srv.idents = identJobs{}
	j, _ = claimFrom(t, c, none)
	res.DiarizeInfo = j.Diarize.String()
	if err := uploadResult(context.Background(), c, j.Lease, res, ""); err != nil {
		t.Fatal(err)
	}
	e, _ := st.Episode(ep.ID)
	if e.ActiveVersionID.Int64 == ver || e.Status != "done" {
		t.Fatalf("no new version: %+v", e)
	}
	if _, err := st.Version(ver); err == nil {
		t.Fatal("the uncorrected previous version should be gone")
	}
	nv := e.ActiveVersionID.Int64
	if o, _ := st.Overlaps(nv); len(o) != 1 {
		t.Fatal("overlaps not stored")
	}
	cs, _ := st.Corrections(nv)
	if len(cs) != 1 || cs[0].Label != personLabel(person) || cs[0].EndMs != 5000 {
		t.Fatalf("names from the helper's voiceprints: %+v", cs)
	}
	if st.IdentStamp(nv) == "" {
		t.Fatal("not stamped: it would be looked at again at once")
	}
	if i := srv.redoSummary(ep.FeedID); i.Left != 0 {
		t.Fatalf("%+v", i)
	}
	if j, _ := claimFrom(t, c, none); j != nil {
		t.Fatalf("still work left: %+v", j)
	}
}

func TestRedoKeepsCorrectedVersions(t *testing.T) {
	st, _, _, _, ver, person := identServer(t)
	old, _ := st.Version(ver)
	st.AddCorrectionID(ver, Correction{Kind: "range", StartMs: 0, EndMs: 5000, Label: personLabel(person)})
	dropReplaced(st, old, 777, redoReplace)
	if _, err := st.Version(ver); err != nil {
		t.Fatal("a version corrected by hand was removed")
	}
	st.db.Exec(`DELETE FROM corrections`)
	dropReplaced(st, old, 777, redoKeep)
	if _, err := st.Version(ver); err != nil {
		t.Fatal("removed although previous versions are kept")
	}

}

func TestRedoAndRebuildPages(t *testing.T) {
	st, _, c, ep, _, _ := identServer(t)
	st.AddUser("admin", "longenough1", roleAdmin)
	cl := &http.Client{Jar: mustJar(t)}
	post := func(path, body string) string {
		r, err := cl.Post(c.URL+path, "application/x-www-form-urlencoded", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b := new(strings.Builder)
		buf := make([]byte, 64<<10)
		for {
			n, e := r.Body.Read(buf)
			b.Write(buf[:n])
			if e != nil {
				return b.String()
			}
		}
	}
	post("/feeds/1/redo-speakers", "action=start")
	if st.FeedRedo(ep.FeedID) != redoOff {
		t.Fatal("a visitor could start it")
	}
	post("/login", "name=admin&password=longenough1")
	for body, want := range map[string]int{"action=start": redoReplace, "action=start&keep=1": redoKeep, "action=stop": redoOff} {
		if h := post("/feeds/1/redo-speakers", body); st.FeedRedo(ep.FeedID) != want || !complete(h) || !strings.Contains(h, `id="speakers"`) {
			t.Fatalf("%s: %d", body, st.FeedRedo(ep.FeedID))
		}
	}
	if h := post("/people/rebuild-samples", ""); !complete(h) || !strings.Contains(h, "Tick the box first") {
		t.Fatal("started without confirmation")
	}
}

// Changing the engine must not pin the old engine's mistakes on the new result.
func TestCarryToAnotherEngine(t *testing.T) {
	st, ep, ver, alice, restore := reidentFixture(t)
	defer restore()
	defer st.Close()
	bob, _ := st.AddPerson("Bob")
	A, B := personLabel(alice), personLabel(bob)
	var segs []Segment
	var toks []Token
	for i := 0; i < 60; i++ {
		segs = append(segs, Segment{i, int64(i) * 1000, int64(i)*1000 + 900, "w."})
		toks = append(toks, Token{i, 0, int64(i) * 1000, int64(i)*1000 + 900, " w.", 1})
	}
	version := func(info string) Version {
		id, _ := st.CreateVersion(Version{EpisodeID: ep.ID, WhisperModel: "m", Language: "en"})
		st.db.Exec(`UPDATE versions SET status='done', audio_file='1.m4a', diarize_info=? WHERE id=?`, info, id)
		st.SaveTranscription(id, segs, toks)
		st.SaveDiarization(id, []Turn{{0, 30000, 0}, {30000, 60000, 1}}, nil, nil)
		v, _ := st.Version(id)
		return v
	}
	_ = ver
	v1 := version("titanet-large, step 1.0s, threshold 0.96")
	st.AddCorrectionID(v1.ID, Correction{Kind: "merge", From: 0, Label: A})                                      // a whole, mixed voice named
	st.AddCorrectionID(v1.ID, Correction{Kind: "range", StartMs: 30000, EndMs: 50000, Label: A, Auto: true})     // recognised wrongly
	st.AddCorrectionID(v1.ID, Correction{Kind: "range", StartMs: 10000, EndMs: 14000, Label: B})                 // really assigned
	st.db.Exec(`INSERT INTO checks(version_id,start_ms,end_ms,created_at) VALUES(?,?,?,1)`, v1.ID, 20000, 25000) // confirmed: Alice
	v2 := version("titanet-large, step 1.0s, threshold 0.90")
	if _, err := carryCorrections(st, v1, v2); err != nil {
		t.Fatal(err)
	}
	named := func(id int64) (n int) { // seconds pinned to a person
		cs, _ := st.Corrections(id)
		for _, c := range cs {
			if c.Kind == "range" && !c.Auto {
				n += int(c.EndMs-c.StartMs) / 1000
			}
		}
		return
	}
	if n := named(v2.ID); n < 45 {
		t.Fatalf("same engine: everything shown should be kept, got %d s", n)
	}
	// from the copy: the originals are found in the first version
	v3 := version("nemotron-3")
	if _, err := carryCorrections(st, v2, v3); err != nil {
		t.Fatal(err)
	}
	cs, _ := st.Corrections(v3.ID)
	var got []string
	for _, c := range cs {
		if c.Kind != "range" {
			t.Fatalf("a whole voice was carried: %+v", c)
		}
		got = append(got, fmtTime(c.StartMs)+" "+fmtTime(c.EndMs)+map[int]string{A: " A", B: " B"}[c.Label])
	}
	if s := strings.Join(got, ", "); s != "00:00:20 00:00:25 A, 00:00:10 00:00:14 B" {
		t.Fatalf("carried to the other engine: %s", s)
	}
	// and again from there: still once each
	v4 := version("resnet34, step 1.0s, threshold 0.50")
	carryCorrections(st, v3, v4)
	if n := named(v4.ID); n != 9 {
		t.Fatalf("carried a second time: %d s", n)
	}
	if h := handPassages(st, v4); len(h) != 2 {
		t.Fatalf("samples would come from %+v", h)
	}
}
