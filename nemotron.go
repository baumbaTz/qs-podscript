package main

// Speaker detection with NVIDIA's Nemotron 3 Diarization (a streaming
// "Sortformer", up to 8 speakers). Unlike the other models it doesn't cut the
// audio into bits and sort them into voices afterwards: it listens to
// everything in order, remembers the speakers and says for every 80 ms how
// likely each of them is talking.
//
// The network runs in ONNX Runtime, one step of 27 s at a time (plus 3 s of
// what follows). What is around it - the spectrogram and the memory of the
// speakers - is a port of NVIDIA NeMo (sortformer_modules.py and the audio
// preprocessor, Copyright (c) 2025 NVIDIA CORPORATION, Apache License 2.0;
// changed: rewritten in Go). Its constants are read from the model file.

/*
#cgo CFLAGS: -I${SRCDIR}/third_party/onnxruntime
#cgo linux LDFLAGS: -ldl
#include <stdlib.h>
#include "ort_bridge.h"
*/
import "C"

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"math/cmplx"
	"sort"
	"unsafe"
)

const (
	nemotronKey  = "nemotron"
	nemotronFile = "nemotron-3-diarization.onnx"
	// unofficial ONNX conversion of nvidia/Nemotron-3-Diarization (OpenMDW 1.1), pinned
	nemotronURL    = "https://huggingface.co/trishtan/nemotron-3-diarization-onnx/resolve/363f3c09898d45cfe3adbded4bf3f09f9ed4383a/sortformer.onnx"
	nemotronSHA256 = "b87e1ee58d2c57869ed076de064a10971186a4cbcb099df67e8f84b5867fd62f"

	nemotronFrameMs  = 80
	nemotronMaxVoice = 8
)

type nemoArray struct {
	Shape []int  `json:"shape"`
	B64   string `json:"b64"`
}

func (a nemoArray) floats() ([]float32, error) {
	b, err := base64.StdEncoding.DecodeString(a.B64)
	if err != nil {
		return nil, err
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return out, nil
}

type nemoConfig struct {
	SampleRate   int       `json:"sample_rate"`
	NFFT         int       `json:"n_fft"`
	WinLength    int       `json:"win_length"`
	Hop          int       `json:"hop_length"`
	Preemph      float64   `json:"preemph"`
	LogGuard     float64   `json:"log_zero_guard"`
	Sub          int       `json:"subsampling_factor"`
	NSpk         int       `json:"n_spk"`
	Dim          int       `json:"emb_dim"`
	CacheLen     int       `json:"spkcache_len"`
	FifoLen      int       `json:"fifo_len"`
	ChunkLen     int       `json:"chunk_len"`
	Left         int       `json:"chunk_left_context"`
	Right        int       `json:"chunk_right_context"`
	UpdatePeriod int       `json:"spkcache_update_period"`
	SilPerSpk    int       `json:"spkcache_sil_frames_per_spk"`
	PredThresh   float64   `json:"pred_score_threshold"`
	BoostLatest  float64   `json:"scores_boost_latest"`
	Strong       float64   `json:"strong_boost_rate"`
	Weak         float64   `json:"weak_boost_rate"`
	MinPosRate   float64   `json:"min_pos_scores_rate"`
	MelFB        nemoArray `json:"mel_fb"`
	Window       nemoArray `json:"window"`
	SilEmb       nemoArray `json:"sil_emb"`

	mels   int
	fb     [][]float32 // per mel band, only [fbFrom, fbFrom+len)
	fbFrom []int
	win    []float64
	sil    []float32
}

func parseNemoConfig(meta string) (*nemoConfig, error) {
	c := &nemoConfig{}
	if err := json.Unmarshal([]byte(meta), c); err != nil {
		return nil, err
	}
	fb, err1 := c.MelFB.floats()
	win, err2 := c.Window.floats()
	sil, err3 := c.SilEmb.floats()
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, err
	}
	bins := c.NFFT/2 + 1
	if len(c.MelFB.Shape) != 2 || c.MelFB.Shape[1] != bins || len(fb) != c.MelFB.Shape[0]*bins || len(win) != c.WinLength ||
		len(sil) != c.Dim || c.NFFT == 0 || c.NFFT&(c.NFFT-1) != 0 || c.SampleRate != sampleRate || c.Sub == 0 || c.Hop == 0 ||
		c.NSpk < 1 || c.Left != 0 || c.Hop*c.Sub*1000 != nemotronFrameMs*sampleRate {
		return nil, fmt.Errorf("unexpected model file")
	}
	c.mels, c.sil = c.MelFB.Shape[0], sil
	for m := 0; m < c.mels; m++ {
		row := fb[m*bins : (m+1)*bins]
		a, b := 0, bins
		for a < b && row[a] == 0 {
			a++
		}
		for b > a && row[b-1] == 0 {
			b--
		}
		c.fb, c.fbFrom = append(c.fb, row[a:b]), append(c.fbFrom, a)
	}
	c.win = make([]float64, c.NFFT) // the shorter window sits in the middle
	for i, v := range win {
		c.win[(c.NFFT-c.WinLength)/2+i] = float64(v)
	}
	return c, nil
}

// fft in place, len(x) a power of two.
func fft(x []complex128) {
	n := len(x)
	shift := 64 - uint(bits.Len(uint(n-1)))
	for i := range x {
		if j := int(bits.Reverse64(uint64(i)) >> shift); j > i {
			x[i], x[j] = x[j], x[i]
		}
	}
	for size := 2; size <= n; size *= 2 {
		h, step := size/2, len(fftTw(n))/(size/2)
		tw := fftTw(n)
		for s := 0; s < n; s += size {
			for k := 0; k < h; k++ {
				t := tw[k*step] * x[s+k+h]
				x[s+k+h] = x[s+k] - t
				x[s+k] += t
			}
		}
	}
}

var fftTable = map[int][]complex128{}

func fftTw(n int) []complex128 {
	t := fftTable[n]
	if t == nil {
		t = make([]complex128, n/2)
		for i := range t {
			t[i] = cmplx.Rect(1, -2*math.Pi*float64(i)/float64(n))
		}
		fftTable[n] = t
	}
	return t
}

// logMel computes the feature frames [from, to) (10 ms each).
func (c *nemoConfig) logMel(audio []float32, from, to int) []float32 {
	out := make([]float32, (to-from)*c.mels)
	buf := make([]complex128, c.NFFT)
	power := make([]float32, c.NFFT/2+1)
	pre := func(i int) float64 { // signal with raised treble; silence outside
		switch {
		case i < 0 || i >= len(audio):
			return 0
		case i == 0:
			return float64(audio[0])
		}
		return float64(audio[i]) - c.Preemph*float64(audio[i-1])
	}
	for f := from; f < to; f++ {
		start := f*c.Hop - c.NFFT/2
		for i := range buf {
			buf[i] = complex(pre(start+i)*c.win[i], 0)
		}
		fft(buf)
		for i := range power {
			re, im := real(buf[i]), imag(buf[i])
			power[i] = float32(re*re + im*im)
		}
		row := out[(f-from)*c.mels:]
		for m, w := range c.fb {
			var s float64
			for i, v := range w {
				s += float64(v) * float64(power[c.fbFrom[m]+i])
			}
			row[m] = float32(math.Log(s + c.LogGuard))
		}
	}
	return out
}

// nemoState: what the model remembers. Rows of Dim values, and their speaker
// probabilities (NSpk values each).
type nemoState struct {
	cache, cacheP []float32
	fifo          []float32
	compressed    bool
}

// update moves the new chunk through the queue into the speaker memory;
// returns the chunk's own probabilities. preds covers [memory, queue, chunk].
func (c *nemoConfig) update(st *nemoState, embs, preds []float32, right int) []float32 {
	d, k := c.Dim, c.NSpk
	nCache, nFifo := len(st.cache)/d, len(st.fifo)/d
	n := len(embs)/d - right
	chunkP := preds[(nCache+nFifo)*k : (nCache+nFifo+n)*k]
	fifo := append(append([]float32(nil), st.fifo...), embs[:n*d]...)
	fifoP := preds[nCache*k : (nCache+nFifo+n)*k]
	if nFifo+n <= c.FifoLen {
		st.fifo = fifo
		return chunkP
	}
	pop := min(max(c.UpdatePeriod, n-c.FifoLen+nFifo), nFifo+n)
	base := preds[:nCache*k]
	if st.compressed {
		base = st.cacheP
	}
	st.cacheP = append(append([]float32(nil), base...), fifoP[:pop*k]...)
	st.cache = append(append([]float32(nil), st.cache...), fifo[:pop*d]...)
	st.fifo = append([]float32(nil), fifo[pop*d:]...)
	if len(st.cache)/d > c.CacheLen {
		c.compress(st)
	}
	return chunkP
}

// compress keeps the CacheLen most telling moments: for each speaker those
// where only that speaker is clearly heard.
func (c *nemoConfig) compress(st *nemoState) {
	k, frames := c.NSpk, len(st.cacheP)/c.NSpk
	perSpk := c.CacheLen/k - c.SilPerSpk
	strong, weak := int(float64(perSpk)*c.Strong), int(float64(perSpk)*c.Weak)
	minPos := int(float64(perSpk) * c.MinPosRate)
	total := frames + c.SilPerSpk
	inf := float32(math.Inf(1))
	scores := make([]float32, total*k) // speaker after speaker
	for f := 0; f < frames; f++ {
		row := st.cacheP[f*k : (f+1)*k]
		var others float64
		for _, p := range row {
			others += math.Log(math.Max(1-float64(p), c.PredThresh))
		}
		for s, p := range row {
			v := -inf
			if p > 0.5 {
				v = float32(math.Log(math.Max(float64(p), c.PredThresh)) - math.Log(math.Max(1-float64(p), c.PredThresh)) + others + math.Ln2)
			}
			scores[s*total+f] = v
		}
	}
	order := make([]int, frames)
	for s := 0; s < k; s++ {
		sc := scores[s*total : (s+1)*total]
		pos := 0
		for _, v := range sc[:frames] {
			if v > 0 {
				pos++
			}
		}
		for f := range sc[:frames] {
			if pos >= minPos && !(sc[f] > 0) {
				sc[f] = -inf
			}
			if f >= c.CacheLen {
				sc[f] += float32(c.BoostLatest)
			}
		}
		for _, b := range []struct {
			n int
			x float32
		}{{strong, 2 * math.Ln2}, {weak, math.Ln2}} {
			for i := range order {
				order[i] = i
			}
			sort.SliceStable(order, func(i, j int) bool { return sc[order[i]] > sc[order[j]] })
			for _, f := range order[:min(b.n, frames)] {
				sc[f] += b.x
			}
		}
		for f := frames; f < total; f++ {
			sc[f] = inf // a little silence between the speakers
		}
	}
	idx := make([]int, len(scores))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(i, j int) bool { return scores[idx[i]] > scores[idx[j]] })
	idx = idx[:c.CacheLen]
	for i, x := range idx {
		if scores[x] == -inf {
			idx[i] = math.MaxInt
		}
	}
	sort.Ints(idx)
	cache, cacheP := make([]float32, 0, c.CacheLen*c.Dim), make([]float32, 0, c.CacheLen*k)
	for _, x := range idx {
		f := x % total
		if x == math.MaxInt || f >= frames {
			cache = append(cache, c.sil...)
			cacheP = append(cacheP, make([]float32, k)...)
			continue
		}
		cache = append(cache, st.cache[f*c.Dim:(f+1)*c.Dim]...)
		cacheP = append(cacheP, st.cacheP[f*k:(f+1)*k]...)
	}
	st.cache, st.cacheP, st.compressed = cache, cacheP, true
}

// nemotronProbs: for every 80 ms the probability of each of the 8 speakers.
func nemotronProbs(samples []float32, modelPath, provider string) ([][nemotronMaxVoice]float32, error) {
	errBuf := (*C.char)(C.calloc(1, 512))
	defer C.free(unsafe.Pointer(errBuf))
	cPath := C.CString(modelPath)
	defer C.free(unsafe.Pointer(cPath))
	cuda := C.int(0)
	if provider == "cuda" {
		cuda = 1
	}
	s := C.qsp_ort_open(cPath, cuda, C.int(sherpaThreads()), errBuf, 512)
	if s == nil {
		return nil, fmt.Errorf("could not load the Nemotron model: %s", C.GoString(errBuf))
	}
	defer C.qsp_ort_close(s)
	cKey := C.CString("lanspeech.sortformer")
	defer C.free(unsafe.Pointer(cKey))
	m := C.qsp_ort_meta(s, cKey)
	if m == nil {
		return nil, fmt.Errorf("the Nemotron model file has no settings inside")
	}
	c, err := parseNemoConfig(C.GoString(m))
	C.free(unsafe.Pointer(m))
	if err != nil {
		return nil, fmt.Errorf("Nemotron model: %w", err)
	}
	if c.NSpk != nemotronMaxVoice {
		return nil, fmt.Errorf("Nemotron model: %d speakers instead of %d", c.NSpk, nemotronMaxVoice)
	}

	// memory must not be empty for the C side, even with 0 rows
	ptr := func(f []float32) *C.float {
		if len(f) == 0 {
			f = make([]float32, 1)
		}
		return (*C.float)(unsafe.Pointer(&f[0]))
	}
	take := func(p *C.float, n C.int64_t) []float32 {
		defer C.free(unsafe.Pointer(p))
		return append([]float32(nil), unsafe.Slice((*float32)(unsafe.Pointer(p)), int(n))...)
	}
	total := len(samples) / c.Hop
	st := &nemoState{}
	var out [][nemotronMaxVoice]float32
	for at := 0; at < total; {
		end := min(at+c.ChunkLen*c.Sub, total)
		look := min(c.Right*c.Sub, total-end)
		feats := c.logMel(samples, at, end+look)
		var pp, pe *C.float
		var np, ne C.int64_t
		if C.qsp_sortformer_step(s, ptr(feats), C.int64_t(end+look-at), C.int64_t(c.mels),
			ptr(st.cache), C.int64_t(len(st.cache)/c.Dim), ptr(st.fifo), C.int64_t(len(st.fifo)/c.Dim), C.int64_t(c.Dim),
			&pp, &np, &pe, &ne, errBuf, 512) != 0 {
			return nil, fmt.Errorf("Nemotron: %s", C.GoString(errBuf))
		}
		preds, embs := take(pp, np), take(pe, ne)
		right := (look + c.Sub - 1) / c.Sub
		if want := (len(st.cache) + len(st.fifo) + len(embs)) / c.Dim * c.NSpk; len(preds) != want || len(embs)/c.Dim <= right {
			return nil, fmt.Errorf("Nemotron: unexpected result (%d values instead of %d)", len(preds), want)
		}
		p := c.update(st, embs, preds, right)
		for i := 0; i+c.NSpk <= len(p); i += c.NSpk {
			var row [nemotronMaxVoice]float32
			for j := range row {
				if row[j] = p[i+j]; row[j] != row[j] {
					return nil, fmt.Errorf("Nemotron: the result is not a number")
				}
			}
			out = append(out, row)
		}
		at = end
	}
	return out, nil
}

const (
	nemoSwitchCost = 6.0 // how sure it must be to change the speaker (about 1/4 s of clear speech)
	nemoFloor      = 0.02
	nemoMinTurnMs  = 240
	nemoMaxGapMs   = 500 // pauses up to this long don't end a turn
)

// nemotronTurns turns the probabilities into turns: one speaker at a time -
// where several talk at once, the one who is clearest - and, separately, the
// stretches with several speakers.
func nemotronTurns(p [][nemotronMaxVoice]float32) (turns []Turn, overlaps []turnSpan) {
	if len(p) == 0 {
		return nil, nil
	}
	const silence = nemotronMaxVoice
	const states = nemotronMaxVoice + 1
	score := func(f int) (s [states]float64) {
		top := float32(0)
		for i, v := range p[f] {
			s[i] = math.Log(math.Max(float64(v), nemoFloor))
			top = max(top, v)
		}
		s[silence] = math.Log(math.Max(1-float64(top), nemoFloor))
		return
	}
	// best path: following every short flicker costs more than it explains
	best := score(0)
	back := make([][states]int8, len(p))
	for f := 1; f < len(p); f++ {
		from := 0
		for i := range best {
			if best[i] > best[from] {
				from = i
			}
		}
		now := score(f)
		var next [states]float64
		for i := range next {
			cost := nemoSwitchCost
			if i == silence {
				cost = 0 // paid when somebody starts, or a change by way of silence would be cheaper
			}
			next[i], back[f][i] = best[i], int8(i)
			if v := best[from] - cost; v > next[i] {
				next[i], back[f][i] = v, int8(from)
			}
			next[i] += now[i]
		}
		best = next
	}
	path := make([]int, len(p))
	at := 0
	for i := range best {
		if best[i] > best[at] {
			at = i
		}
	}
	for f := len(p) - 1; f >= 0; f-- {
		path[f] = at
		at = int(back[f][at])
	}
	for f := 0; f < len(path); {
		g := f
		for g < len(path) && path[g] == path[f] {
			g++
		}
		if path[f] != silence {
			t := Turn{StartMs: int64(f) * nemotronFrameMs, EndMs: int64(g) * nemotronFrameMs, Cluster: path[f]}
			if n := len(turns); n > 0 && turns[n-1].Cluster == t.Cluster && t.StartMs-turns[n-1].EndMs <= nemoMaxGapMs {
				turns[n-1].EndMs = t.EndMs
			} else {
				turns = append(turns, t)
			}
		}
		f = g
	}
	kept := turns[:0]
	for _, t := range turns {
		if t.EndMs-t.StartMs >= nemoMinTurnMs {
			kept = append(kept, t)
		}
	}
	turns = kept
	for f := 0; f < len(p); f++ {
		n := 0
		for _, v := range p[f] {
			if v > 0.5 {
				n++
			}
		}
		if n < 2 {
			continue
		}
		a := int64(f) * nemotronFrameMs
		if n := len(overlaps); n > 0 && a-overlaps[n-1].EndMs <= nemotronFrameMs {
			overlaps[n-1].EndMs = a + nemotronFrameMs
		} else {
			overlaps = append(overlaps, turnSpan{a, a + nemotronFrameMs})
		}
	}
	return turns, overlaps
}
