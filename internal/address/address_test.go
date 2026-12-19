package address

import (
	"strings"
	"testing"
)

func TestPlainAndKeyed(t *testing.T) {
	data := []byte("고객 데이터는 사내 서버 밖으로 반출할 수 없다.")
	plain := New(nil)
	k1 := New([]byte("0123456789abcdef0123456789abcdef"))
	k2 := New([]byte("fedcba9876543210fedcba9876543210"))
	p, a1, a2 := plain.Of(data), k1.Of(data), k2.Of(data)
	if !strings.HasPrefix(p, Prefix) || !strings.HasPrefix(a1, KeyedPrefix) || len(a1) != Len {
		t.Fatalf("prefixes: %s %s", p, a1)
	}
	if a1 == a2 || a1[4:] == p[4:] {
		t.Fatal("keyed addresses must differ by key and from the plain one")
	}
	if !Valid(a1) || !Valid(p) {
		t.Fatal("both kinds are valid addresses")
	}
	if !k1.Verify(a1, data) || k2.Verify(a1, data) || plain.Verify(a1, data) {
		t.Fatal("a keyed address verifies only with its key")
	}
	if !k1.Verify(p, data) || !plain.Verify(p, data) || k1.Verify(p, []byte("other")) {
		t.Fatal("a plain address verifies with SHA-256 whatever the key")
	}
	if Of(data) != p {
		t.Fatal("Of and the plain Addresser differ")
	}
}
