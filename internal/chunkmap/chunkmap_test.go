package chunkmap

import (
	"fmt"
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/model"
)

func refs(n int) ([]model.ChunkRef, int64) {
	var out []model.ChunkRef
	var off int64
	for i := 0; i < n; i++ {
		size := int64(100 + i*37%5000)
		out = append(out, model.ChunkRef{Address: address.Of([]byte(fmt.Sprint(i))), Offset: off, Size: size})
		off += size
	}
	return out, off
}

func TestRoundTripAndSize(t *testing.T) {
	for _, n := range []int{0, 1, 3, 1201, 10000} {
		in, total := refs(n)
		txt, err := Text(in, nil)
		if err != nil {
			t.Fatal(err)
		}
		out, err := FromText(txt, total)
		if err != nil {
			t.Fatalf("%d chunks: %v", n, err)
		}
		if len(out) != n || n > 0 && (out[n-1] != in[n-1] || out[0] != in[0]) {
			t.Fatalf("%d chunks: round trip differs", n)
		}
		if n == 10000 && len(txt) > 500_000 {
			t.Fatalf("10,000 chunks take %d bytes as text", len(txt))
		}
	}
}

func TestRejectsBadInput(t *testing.T) {
	in, total := refs(5)
	txt, _ := Text(in, nil)
	if _, err := FromText(txt, total+1); err == nil {
		t.Fatal("wrong total accepted")
	}
	if _, err := FromText(txt[:len(txt)-6], total); err == nil {
		t.Fatal("truncated map accepted")
	}
	if _, err := FromText(strings.Replace(txt, "cvm1:", "cvm9:", 1), total); err == nil {
		t.Fatal("unknown prefix accepted")
	}
	in[2].Offset++
	if _, err := Text(in, nil); err == nil {
		t.Fatal("non-contiguous offsets accepted")
	}
}

func TestKeyedMaps(t *testing.T) {
	k := address.New([]byte("0123456789abcdef0123456789abcdef"))
	var refs []model.ChunkRef
	var off int64
	for i := 0; i < 50; i++ {
		refs = append(refs, model.ChunkRef{Address: k.Of([]byte(fmt.Sprint(i))), Offset: off, Size: 10})
		off += 10
	}
	txt, err := Text(refs, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := FromText(txt, off)
	if err != nil || out[7] != refs[7] || !address.Keyed(out[0].Address) {
		t.Fatalf("keyed round trip: %v", err)
	}
	refs[3].Address = address.Of([]byte("plain"))
	if _, err := Text(refs, nil); err == nil {
		t.Fatal("a map mixing plain and keyed addresses was accepted")
	}
}
