package chunkstore

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/address"
)

func TestPutGetDedupAndReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Options{Sync: true})
	if err != nil {
		t.Fatal(err)
	}
	text := []byte(strings.Repeat("compressible context text ", 200))
	addr, created, err := s.Put(text)
	if err != nil || !created || addr != address.Of(text) {
		t.Fatalf("put: %s %v %v", addr, created, err)
	}
	if _, created, _ := s.Put(text); created {
		t.Fatal("the same bytes were stored twice")
	}
	got, err := s.Get(addr)
	if err != nil || !bytes.Equal(got, text) {
		t.Fatalf("get: %v", err)
	}
	if st := s.Stats(); st.Chunks != 1 || st.Bytes >= int64(len(text)) {
		t.Fatalf("stats %+v: expected one compressed chunk", st)
	}
	// A restart finds the same chunks under the same addresses.
	s2, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if st := s2.Stats(); st.Chunks != 1 {
		t.Fatalf("after reopen: %+v", st)
	}
	if got, err := s2.Get(addr); err != nil || !bytes.Equal(got, text) {
		t.Fatalf("after reopen: %v", err)
	}
}

func TestCorruptionIsDetected(t *testing.T) {
	s, _ := Open(t.TempDir(), Options{Compression: CompressNone})
	addr, _, _ := s.Put([]byte("the original chunk bytes, long enough to matter"))
	p := s.path(addr)
	raw, _ := os.ReadFile(p)
	raw[len(raw)-1] ^= 0xff
	os.WriteFile(p, raw, 0o640)
	if _, err := s.Get(addr); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("a modified chunk was returned: %v", err)
	}
	if _, err := s.PutAddr(addr, []byte("other bytes")); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bytes stored under a wrong address: %v", err)
	}
}

func TestCapacityAndDelete(t *testing.T) {
	s, _ := Open(t.TempDir(), Options{MaxBytes: 1000, Compression: CompressNone})
	a, _, err := s.Put(bytes.Repeat([]byte{1}, 600))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(bytes.Repeat([]byte{2}, 600)); !errors.Is(err, ErrFull) {
		t.Fatalf("over capacity: %v", err)
	}
	if err := s.Delete(a); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(bytes.Repeat([]byte{2}, 600)); err != nil {
		t.Fatalf("space was not given back by delete: %v", err)
	}
	if _, err := s.Get(a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted chunk: %v", err)
	}
}
