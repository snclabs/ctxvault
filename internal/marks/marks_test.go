package marks

import (
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/address"
)

func TestSentences(t *testing.T) {
	got := Sentences("# 보안 정책\n\n- 고객 데이터는   반출할 수\t없다.  외부에는 식별자만 전달한다! 네.\nIs it v1.2 already? Yes it is.", 6)
	// "보안 정책" (5 characters) and "네." are below the minimum of 6.
	want := []string{"고객 데이터는 반출할 수 없다.", "외부에는 식별자만 전달한다!", "Is it v1.2 already?", "Yes it is."}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sentences:\n%q\nwant\n%q", got, want)
	}
}

// The same sentence gets the same mark whatever its layout and
// surroundings; keys change marks; sampling keeps the smallest.
func TestMarks(t *testing.T) {
	a := address.New(nil)
	o := Options{MinChars: 12}
	m1, _ := Of(a, []byte("서론이다. 고객 데이터는 사내 서버 밖으로 반출할 수 없다. 끝."), o)
	m2, _ := Of(a, []byte("전혀 다른 문단 안에서도\n> 고객 데이터는  사내 서버 밖으로\t반출할 수 없다.\n맺음말은 이렇게 다르게 쓴다."), o)
	shared := 0
	set := map[uint64]bool{}
	for _, m := range m1 {
		set[m] = true
	}
	for _, m := range m2 {
		if set[m] {
			shared++
		}
	}
	if shared != 1 {
		t.Fatalf("the sentence with other spacing and a quote marker should match once, got %d", shared)
	}
	m3, _ := Of(a, []byte("다른 글.\n\n- 고객 데이터는  사내 서버 밖으로 반출할 수 없다.\n"), o)
	if len(m3) != 1 || !set[m3[0]] {
		t.Fatalf("the shared sentence was not marked alike: %v vs %v", m1, m3)
	}
	if got := Shared(a, []byte("고객 데이터는 사내 서버 밖으로 반출할 수 없다. 그 밖의 문장은 다르다."), 12, set, 5); len(got) != 1 || !strings.HasPrefix(got[0], "고객 데이터는") {
		t.Fatalf("shared sentences: %q", got)
	}
	k, _ := Of(address.New([]byte("0123456789abcdef0123456789abcdef")), []byte("고객 데이터는 사내 서버 밖으로 반출할 수 없다."), o)
	if set[k[0]] {
		t.Fatal("a keyed mark equals the plain one")
	}
	var b strings.Builder
	for i := 0; i < 300; i++ {
		b.WriteString("문장 번호 ")
		b.WriteString(strings.Repeat("가", i%7+1))
		b.WriteString(string(rune('가' + i)))
		b.WriteString(" 은 서로 다르다.\n")
	}
	all, _ := Of(a, []byte(b.String()), o)
	some, sampled := Of(a, []byte(b.String()), Options{MinChars: 12, Max: 50})
	if !sampled || len(some) != 50 || some[49] != all[49] {
		t.Fatalf("sampling: %d of %d, sampled=%v", len(some), len(all), sampled)
	}
	if m, _ := Of(a, []byte{0xff, 0x00, 0x01}, o); m != nil {
		t.Fatal("binary data got marks")
	}
}
