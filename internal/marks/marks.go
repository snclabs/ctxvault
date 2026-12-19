// Package marks computes sentence marks: one 64-bit fingerprint per sentence
// of a text, made from the sentence with its whitespace normalized. Marks
// are stored with a context's address map, so two contexts that share a
// sentence are related even when no whole paragraph is the same.
//
// Marks are fingerprints, not addresses: no chunk is stored under them. With
// an address key they are keyed like addresses, so they cannot be reproduced
// from a guessed sentence without the key.
package marks

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/model"
)

// Options select which sentences get a mark.
type Options struct {
	MinChars int // sentences shorter than this (in characters) are skipped
	Max      int // keep at most this many marks (0 = all)
}

// Text reports whether data should be treated as text.
func Text(data []byte) bool {
	return utf8.Valid(data) && !strings.ContainsRune(string(data[:min(len(data), 8<<10)]), 0)
}

func terminator(r rune) bool {
	switch r {
	case '.', '!', '?', '。', '！', '？', '…':
		return true
	}
	return false
}

// Sentences splits text into sentences: at line ends, and after a sentence
// terminator followed by whitespace. Each sentence is returned with its
// whitespace runs collapsed to single spaces and list or heading markers at
// its start removed, so layout does not change a sentence's mark.
func Sentences(text string, minChars int) []string {
	var out []string
	emit := func(s string) {
		s = strings.Join(strings.Fields(s), " ")
		s = strings.TrimLeft(s, "#>*-+ ")
		if utf8.RuneCountInString(s) >= max(minChars, 1) {
			out = append(out, s)
		}
	}
	start := 0
	prevTerm := false
	for i, r := range text {
		switch {
		case r == '\n':
			emit(text[start:i])
			start = i + 1
			prevTerm = false
		case prevTerm && unicode.IsSpace(r):
			emit(text[start:i])
			start = i
			prevTerm = false
		default:
			prevTerm = terminator(r)
		}
	}
	emit(text[start:])
	return out
}

// Of returns the marks of data: sorted, without repeats. When there are more
// than o.Max, the o.Max smallest are kept (a bottom-k sample: two contexts
// that share many sentences still share sampled marks) and sampled is true.
func Of(a *address.Addresser, data []byte, o Options) (marks model.Marks, sampled bool) {
	if !Text(data) {
		return nil, false
	}
	for _, s := range Sentences(string(data), o.MinChars) {
		marks = append(marks, a.Mark(s))
	}
	slices.Sort(marks)
	marks = slices.Compact(marks)
	if o.Max > 0 && len(marks) > o.Max {
		return marks[:o.Max:o.Max], true
	}
	return marks, false
}

// Shared returns the sentences of data whose mark is in want, in order and
// without repeats, at most limit of them.
func Shared(a *address.Addresser, data []byte, minChars int, want map[uint64]bool, limit int) []string {
	if len(want) == 0 || !Text(data) {
		return nil
	}
	var out []string
	seen := map[uint64]bool{}
	for _, s := range Sentences(string(data), minChars) {
		m := a.Mark(s)
		if want[m] && !seen[m] {
			seen[m] = true
			out = append(out, s)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}
