package chunker

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

func split(t *testing.T, data []byte, o Options) [][]byte {
	t.Helper()
	o, err := o.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	ends := Split(data, o)
	var out [][]byte
	prev := 0
	for i, e := range ends {
		if e <= prev {
			t.Fatalf("chunk %d: end %d not after %d", i, e, prev)
		}
		out = append(out, data[prev:e])
		prev = e
	}
	if len(data) > 0 && prev != len(data) {
		t.Fatalf("chunks end at %d, data has %d bytes", prev, len(data))
	}
	return out
}

func sample(n int, seed int64) []byte {
	r := rand.New(rand.NewSource(seed))
	words := []string{"context", "vault", "주소", "조각", "데이터베이스", "address", "the", "a", "chunk", "모델", "응답"}
	var b strings.Builder
	for b.Len() < n {
		switch r.Intn(20) {
		case 0:
			b.WriteString(".\n\n")
		case 1:
			b.WriteString(". ")
		case 2:
			b.WriteString("\n")
		default:
			b.WriteString(words[r.Intn(len(words))] + " ")
		}
	}
	return []byte(b.String())
}

// Every strategy gives back the exact input, respects the size bounds and
// never cuts a UTF-8 character in two (text).
func TestLosslessAndBounded(t *testing.T) {
	inputs := [][]byte{sample(100, 1), sample(70_000, 2), sample(300_000, 3), bytes.Repeat([]byte{0xAB}, 200_000)}
	rnd := make([]byte, 250_000)
	rand.New(rand.NewSource(4)).Read(rnd)
	inputs = append(inputs, rnd)
	for _, strat := range []string{Paragraph, Text, CDC, Fixed} {
		for i, in := range inputs {
			o, _ := Options{Strategy: strat}.Normalize()
			chunks := split(t, in, o)
			if !bytes.Equal(bytes.Join(chunks, nil), in) {
				t.Fatalf("%s input %d: chunks do not rebuild the input", strat, i)
			}
			for j, c := range chunks {
				if len(c) > o.Max {
					t.Fatalf("%s input %d chunk %d: %d bytes > max %d", strat, i, j, len(c), o.Max)
				}
				if strat != Paragraph && j < len(chunks)-1 && len(c) < o.Min {
					t.Fatalf("%s input %d chunk %d: %d bytes < min %d", strat, i, j, len(c), o.Min)
				}
				if (strat == Text || strat == Paragraph) && utf8.Valid(in) && !utf8.Valid(c) {
					t.Fatalf("text input %d chunk %d is not valid UTF-8: a character was cut", i, j)
				}
			}
		}
	}
}

// The text strategy prefers paragraph ends over anything else in the window.
func TestTextPrefersParagraphs(t *testing.T) {
	para := strings.Repeat("문장 하나는 이렇게 끝난다. ", 40) // ~1.4 KB
	doc := []byte(strings.Repeat(para+"\n\n", 30))
	o := Options{Strategy: Text, Min: 512, Target: 2048, Max: 4096}
	for i, c := range split(t, doc, o) {
		if !bytes.HasSuffix(c, []byte("\n\n")) {
			t.Fatalf("chunk %d does not end at a paragraph: ...%q", i, c[max(0, len(c)-20):])
		}
	}
}

// An insertion near the start of a large input changes only the chunks
// around it under cdc: most addresses stay the same.
func TestCDCResistsShifts(t *testing.T) {
	data := make([]byte, 1<<20)
	rand.New(rand.NewSource(7)).Read(data)
	edited := append(append(append([]byte{}, data[:5000]...), []byte("INSERTED BYTES")...), data[5000:]...)
	o, _ := Options{Strategy: CDC}.Normalize()
	set := map[string]bool{}
	for _, c := range split(t, data, o) {
		set[string(c)] = true
	}
	after := split(t, edited, o)
	same := 0
	for _, c := range after {
		if set[string(c)] {
			same++
		}
	}
	if same < len(after)-3 {
		t.Fatalf("only %d of %d chunks survived a 14-byte insertion", same, len(after))
	}
	// Fixed-size chunking, for contrast, loses almost all of them.
	fo, _ := Options{Strategy: Fixed}.Normalize()
	fset := map[string]bool{}
	for _, c := range split(t, data, fo) {
		fset[string(c)] = true
	}
	fsame := 0
	for _, c := range split(t, edited, fo) {
		if fset[string(c)] {
			fsame++
		}
	}
	if fsame > 2 {
		t.Fatalf("fixed chunking kept %d chunks; the comparison is not meaningful", fsame)
	}
}

func TestResolveAndNormalize(t *testing.T) {
	if Resolve(Auto, "application/json", []byte{0xff}) != Paragraph {
		t.Fatal("a JSON media type should choose paragraph")
	}
	if Resolve(Auto, "", []byte("plain words")) != Paragraph {
		t.Fatal("valid UTF-8 should choose paragraph")
	}
	if Resolve(Auto, "", []byte{0, 1, 2, 0xff}) != CDC {
		t.Fatal("binary should choose cdc")
	}
	if _, err := (Options{Strategy: "words"}).Normalize(); err == nil {
		t.Fatal("unknown strategy accepted")
	}
	if _, err := (Options{Strategy: Text, Min: 4096, Target: 1024}).Normalize(); err == nil {
		t.Fatal("min > target accepted")
	}
	if Split(nil, Defaults(Text)) != nil {
		t.Fatal("empty input should have no chunks")
	}
}

// A paragraph is the same chunk wherever it appears: what comes before or
// after it, and how many line ends follow it, do not change its bytes.
func TestParagraphsAlignAcrossDocuments(t *testing.T) {
	shared := "고객 데이터는 사내 서버 밖으로 반출할 수 없으며, 외부 시스템에는 식별자만 전달한다."
	docs := [][]byte{
		[]byte("# 보안 정책 v3\n\n제1조 목적. 이 정책은 데이터 취급 기준을 정한다.\n\n" + shared + "\n\n제3조 보관 기간은 1년이다.\n"),
		[]byte("RAG 설계 메모. 검색 대상 문서는 매일 새벽에 갱신한다.\n\n" + shared + "\n"),
		[]byte(shared),
		[]byte("짧음\n\n\n\n" + shared + "   \r\n\r\n끝"),
		[]byte("\n\n" + shared + "\n\n\n"),
	}
	o, _ := Options{Strategy: Paragraph}.Normalize()
	for i, d := range docs {
		found := false
		for _, c := range split(t, d, o) {
			if string(c) == shared {
				found = true
			}
		}
		if !found {
			t.Fatalf("document %d: the shared paragraph is not a chunk of its own", i)
		}
	}
	odd := []byte("a\r\n\r\nb\n \t\n\nc\nd\n\n\n\ne")
	var texts []string
	for _, c := range split(t, odd, o) {
		if !Blank(c) {
			texts = append(texts, string(c))
		}
	}
	if strings.Join(texts, "|") != "a|b|c\nd|e" {
		t.Fatalf("paragraph texts of %q: %q", odd, texts)
	}
	long := []byte(strings.Repeat("문장 하나. ", 5000))
	for _, c := range split(t, long, o) {
		if len(c) > o.Max {
			t.Fatalf("chunk of %d bytes > max %d", len(c), o.Max)
		}
	}
}
