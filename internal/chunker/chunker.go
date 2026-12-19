// Package chunker splits a context into chunks. Every strategy is lossless:
// the chunks are contiguous ranges of the input, so concatenating them in
// order gives back the exact bytes.
//
//   - paragraph: every paragraph's text is its own chunk and the whitespace
//     between paragraphs is kept in separate chunks, so the same paragraph
//     has the same address in every context that contains it, whatever
//     surrounds it — which is what finding related contexts by shared
//     addresses needs. A paragraph longer than the maximum is split at
//     sentence ends.
//   - text: cuts at the strongest boundary near the target size: a blank line
//     or a heading first, then a line end, a sentence end, a space, and as a
//     last resort any character boundary. Chunks follow paragraphs and
//     sentences, which suits prompts, documents and conversation logs.
//   - cdc: content-defined chunking with a rolling hash. A boundary depends
//     only on the bytes around it, so an edit moves the boundaries near the
//     edit and leaves the rest of the chunks, and their addresses, as they
//     were. Suits binary data and large files that change in place.
//   - fixed: equal-sized pieces.
//   - auto: paragraph for valid UTF-8 or a textual media type, cdc otherwise.
package chunker

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Strategies.
const (
	Auto      = "auto"
	Paragraph = "paragraph"
	Text      = "text"
	CDC       = "cdc"
	Fixed     = "fixed"
)

// Hard bounds on chunk sizes.
const (
	MinChunk = 64
	MaxChunk = 16 << 20
)

// Options select a strategy and its sizes in bytes. Zero sizes take the
// defaults of the strategy.
type Options struct {
	Strategy string `json:"strategy"`
	Min      int    `json:"min"`
	Target   int    `json:"target"`
	Max      int    `json:"max"`
}

// Defaults returns the default sizes of a strategy.
func Defaults(strategy string) Options {
	switch strategy {
	case CDC:
		return Options{Strategy: CDC, Min: 2 << 10, Target: 8 << 10, Max: 64 << 10}
	case Fixed:
		return Options{Strategy: Fixed, Min: 8 << 10, Target: 8 << 10, Max: 8 << 10}
	case Paragraph:
		// Min is not a merge threshold here: a short paragraph is still a
		// chunk of its own. Target and Max split over-long paragraphs.
		return Options{Strategy: Paragraph, Min: MinChunk, Target: 4 << 10, Max: 16 << 10}
	default:
		return Options{Strategy: strategy, Min: 512, Target: 4 << 10, Max: 16 << 10}
	}
}

// Normalize fills in defaults and checks the sizes.
func (o Options) Normalize() (Options, error) {
	if o.Strategy == "" {
		o.Strategy = Auto
	}
	switch o.Strategy {
	case Auto, Paragraph, Text, CDC, Fixed:
	default:
		return o, fmt.Errorf("unknown chunking strategy %q (use auto, paragraph, text, cdc or fixed)", o.Strategy)
	}
	d := Defaults(o.Strategy)
	if o.Strategy == Fixed {
		if o.Target == 0 {
			o.Target = d.Target
		}
		o.Min, o.Max = o.Target, o.Target
	}
	if o.Min == 0 {
		o.Min = d.Min
	}
	if o.Target == 0 {
		o.Target = d.Target
	}
	if o.Max == 0 {
		o.Max = d.Max
	}
	if o.Min < MinChunk || o.Max > MaxChunk || o.Min > o.Target || o.Target > o.Max {
		return o, fmt.Errorf("chunk sizes must satisfy %d <= min <= target <= max <= %d (got min %d, target %d, max %d)", MinChunk, MaxChunk, o.Min, o.Target, o.Max)
	}
	return o, nil
}

// Resolve picks the concrete strategy for data under "auto".
func Resolve(strategy, contentType string, data []byte) string {
	if strategy != Auto && strategy != "" {
		return strategy
	}
	if textual(contentType) {
		return Paragraph
	}
	sample := data
	if len(sample) > 8<<10 {
		sample = sample[:8<<10]
		// Do not let a cut in the middle of a character decide.
		for i := 0; i < utf8.UTFMax && len(sample) > 0 && !utf8.RuneStart(data[len(sample)]); i++ {
			sample = sample[:len(sample)-1]
		}
	}
	if utf8.Valid(sample) && !strings.ContainsRune(string(sample), 0) {
		return Paragraph
	}
	return CDC
}

func textual(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	switch {
	case strings.HasPrefix(ct, "text/"):
		return true
	case strings.HasSuffix(ct, "+json"), strings.HasSuffix(ct, "+xml"):
		return true
	}
	switch ct {
	case "application/json", "application/x-ndjson", "application/xml", "application/yaml", "application/x-yaml", "application/markdown":
		return true
	}
	return false
}

// Split returns the end offsets of the chunks of data, in order. The last
// value is len(data). Empty data has no chunks.
func Split(data []byte, o Options) []int {
	if len(data) == 0 {
		return nil
	}
	switch o.Strategy {
	case Paragraph:
		return splitParagraphs(data, o)
	case Text:
		return splitText(data, o)
	case CDC:
		return splitCDC(data, o)
	default:
		return splitFixed(data, o.Target)
	}
}

func splitFixed(data []byte, size int) []int {
	var ends []int
	for end := size; ; end += size {
		if end >= len(data) {
			return append(ends, len(data))
		}
		ends = append(ends, end)
	}
}

// splitParagraphs makes every paragraph's text a chunk of its own and the
// whitespace between paragraphs (line ends, blank lines, trailing spaces)
// separate chunks. The same paragraph therefore has the same bytes, and the
// same address, wherever it appears: first, last, followed by one blank line
// or three. A paragraph longer than Max is split inside, at the strongest
// boundaries near Target, starting from its own first byte.
func splitParagraphs(data []byte, o Options) []int {
	var ends []int
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
	i := 0
	for i < len(data) {
		// Whitespace run (between paragraphs, or at the start).
		if isSpace(data[i]) {
			j := i
			for j < len(data) && isSpace(data[j]) {
				j++
			}
			ends = append(ends, j)
			i = j
			continue
		}
		// Paragraph: up to a line end followed by a blank line, or the end.
		j := i
		end := len(data)
		for j < len(data) {
			if data[j] == '\n' {
				k := j + 1
				for k < len(data) && (data[k] == ' ' || data[k] == '\t' || data[k] == '\r') {
					k++
				}
				if k < len(data) && data[k] == '\n' {
					end = j
					break
				}
			}
			j++
		}
		// The paragraph's text ends at its last non-space byte.
		textEnd := end
		for textEnd > i && isSpace(data[textEnd-1]) {
			textEnd--
		}
		if textEnd-i > o.Max {
			for _, e := range splitText(data[i:textEnd], o) {
				ends = append(ends, i+e)
			}
		} else {
			ends = append(ends, textEnd)
		}
		i = textEnd
	}
	return ends
}

// Blank reports whether a chunk is only whitespace (a separator between
// paragraphs); such chunks say nothing about content and are left out when
// looking for related contexts.
func Blank(b []byte) bool {
	for _, c := range b {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return false
		}
	}
	return true
}

// Boundary strength for text: a cut at position p ends the chunk with data[p-1].
const (
	lvRune = iota
	lvSpace
	lvSentence
	lvLine
	lvParagraph
)

func splitText(data []byte, o Options) []int {
	var ends []int
	start := 0
	for start < len(data) {
		if len(data)-start <= o.Max {
			ends = append(ends, len(data))
			break
		}
		lo, hi, target := start+o.Min, start+o.Max, start+o.Target
		best, bestLv, bestDist := -1, -1, 0
		for p := lo; p <= hi; p++ {
			lv := textLevel(data, p)
			if lv < 0 {
				continue
			}
			d := p - target
			if d < 0 {
				d = -d
			}
			if lv > bestLv || lv == bestLv && d < bestDist {
				best, bestLv, bestDist = p, lv, d
			}
		}
		if best < 0 { // no character boundary in the window: cannot happen with valid sizes, but stay safe
			best = hi
		}
		ends = append(ends, best)
		start = best
	}
	return ends
}

// textLevel returns the strength of a cut before data[p], or -1 when p is
// inside a UTF-8 sequence.
func textLevel(data []byte, p int) int {
	if p <= 0 || p >= len(data) || !utf8.RuneStart(data[p]) {
		return -1
	}
	prev := data[p-1]
	switch {
	case prev == '\n':
		if p >= 2 && (data[p-2] == '\n' || data[p-2] == '\r' && p >= 3 && data[p-3] == '\n') {
			return lvParagraph
		}
		if data[p] == '#' {
			return lvParagraph
		}
		return lvLine
	case prev == ' ' || prev == '\t':
		if p >= 2 {
			switch data[p-2] {
			case '.', '!', '?', ':', ';':
				return lvSentence
			}
		}
		return lvSpace
	}
	// Full-width sentence ends: U+3002, U+FF01, U+FF1F.
	if p >= 3 && data[p-3] == 0xE3 && data[p-2] == 0x80 && data[p-1] == 0x82 ||
		p >= 3 && data[p-3] == 0xEF && data[p-2] == 0xBC && (data[p-1] == 0x81 || data[p-1] == 0x9F) {
		return lvSentence
	}
	return lvRune
}

// gear is a fixed table of 256 pseudo-random words for the rolling hash. It
// is generated from a constant seed, so boundaries are the same on every
// machine and in every release that keeps ChunkFormat.
var gear = func() (t [256]uint64) {
	x := uint64(0x6374787661756c74) // seed
	for i := range t {
		x += 0x9E3779B97F4A7C15
		z := x
		z = (z ^ z>>30) * 0xBF58476D1CE4E5B9
		z = (z ^ z>>27) * 0x94D049BB133111EB
		t[i] = z ^ z>>31
	}
	return
}()

func log2(n int) int {
	b := 0
	for n > 1 {
		n >>= 1
		b++
	}
	return b
}

func splitCDC(data []byte, o Options) []int {
	bits := log2(o.Target)
	// Normalized chunking: a stricter mask before the target size and a
	// looser one after it pull chunk sizes towards the target.
	maskS := ^uint64(0) << (64 - min(bits+2, 63))
	maskL := ^uint64(0) << (64 - max(bits-2, 1))
	var ends []int
	start := 0
	for start < len(data) {
		n := len(data) - start
		if n <= o.Min {
			ends = append(ends, len(data))
			break
		}
		if n > o.Max {
			n = o.Max
		}
		normal := o.Target
		if n < normal {
			normal = n
		}
		var fp uint64
		cut := n
		// The hash shifts one bit per byte, so only the last 64 bytes affect
		// it. Bytes before Min never end a chunk; warming the hash on the 64
		// bytes before Min makes a boundary depend only on nearby content.
		i := max(o.Min-64, 0)
		for ; i < o.Min; i++ {
			fp = fp<<1 + gear[data[start+i]]
		}
		for ; i < normal; i++ {
			fp = fp<<1 + gear[data[start+i]]
			if fp&maskS == 0 {
				cut = i + 1
				goto done
			}
		}
		for ; i < n; i++ {
			fp = fp<<1 + gear[data[start+i]]
			if fp&maskL == 0 {
				cut = i + 1
				goto done
			}
		}
	done:
		ends = append(ends, start+cut)
		start += cut
	}
	return ends
}
