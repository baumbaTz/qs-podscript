package main

import "strings"

// Smoothing who says which word.
//
// Speaker detection is a few tenths of a second off now and then, or takes a
// cough or an "mhm" for a change of speaker, which cuts sentences in two.
// People mostly take turns at the end of a sentence or after a pause. So a
// change there is cheap, one in the middle of a sentence has to be backed by
// enough words. Words assigned by hand always stay as they are.

const (
	smoothMid     = 1.6 // cost of a change in the middle of a sentence, in words
	smoothEnd     = 0.3 // ... at the end of a sentence or after a pause
	smoothPauseMs = 600
)

type smoother struct {
	label []int
	hard  []bool
	end   []bool // a sentence or pause ends before this word
	last  int64  // end of the previous word
	stop  bool   // the previous word ended a sentence
}

func endsSentence(w string) bool {
	w = strings.TrimRight(w, "\"'”’)]»")
	return strings.HasSuffix(w, ".") || strings.HasSuffix(w, "?") || strings.HasSuffix(w, "!") || strings.HasSuffix(w, "…")
}

func (s *smoother) add(text string, a, b int64, label int, hard bool) {
	s.end = append(s.end, len(s.label) == 0 || s.stop || a-s.last > smoothPauseMs)
	s.label = append(s.label, label)
	s.hard = append(s.hard, hard)
	s.stop, s.last = endsSentence(text), b
}

// labels finds the cheapest way through all words: a word given to somebody
// else than detected costs 1, a change of speaker as above.
func (s *smoother) labels() []int {
	n := len(s.label)
	idx := map[int]int{}
	var ids []int
	for _, l := range s.label {
		if _, ok := idx[l]; !ok {
			idx[l] = len(ids)
			ids = append(ids, l)
		}
	}
	if len(ids) < 2 {
		return s.label
	}
	const never = 1e9
	cost := make([]float64, len(ids))
	from := make([]int32, n*len(ids))
	for i := 0; i < n; i++ {
		best := 0
		for k, c := range cost {
			if c < cost[best] {
				best = k
			}
		}
		change := cost[best] + smoothMid
		if s.end[i] {
			change = cost[best] + smoothEnd
		}
		if s.hard[i] || i > 0 && s.hard[i-1] {
			change = cost[best] // where a passage assigned by hand begins and ends is known
		}
		mine := idx[s.label[i]]
		for k := range cost {
			from[i*len(ids)+k] = int32(k)
			if k != best && change <= cost[k]+1e-9 { // undecided: the one talking goes on
				cost[k], from[i*len(ids)+k] = change, int32(best)
			}
			if k != mine {
				if s.hard[i] {
					cost[k] += never
				} else {
					cost[k]++
				}
			}
		}
	}
	at := 0
	for k, c := range cost {
		if c < cost[at] {
			at = k
		}
	}
	out := make([]int, n)
	for i := n - 1; i >= 0; i-- {
		out[i] = ids[at]
		at = int(from[i*len(ids)+at])
	}
	return out
}
