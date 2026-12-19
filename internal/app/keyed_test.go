package app

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/model"
)

const keyA = "address-key-A-0123456789abcdef0123456789"
const keyB = "address-key-B-0123456789abcdef0123456789"

// With an address key, addresses in the mapping database are keyed; nodes
// with the same key share chunks and bundles, a node with another key cannot
// use them, and lookups by content still work.
func TestKeyedAddresses(t *testing.T) {
	root := t.TempDir()
	mapping := filepath.Join(root, "map", "m.db")
	mk := func(dir, key, mapping string) *node {
		c := newConfig(t, filepath.Join(root, dir), mapping)
		c.Storage.AddressKey = key
		if fs := c.Check(KindOK); len(fs) > 0 {
			t.Fatal(fs)
		}
		return start(t, c)
	}
	a := mk("a", keyA, mapping)
	body := []byte("# 보안 정책\n\n고객 데이터는 사내 서버 밖으로 반출할 수 없으며, 외부 시스템에는 식별자만 전달한다.\n\n제3조 보관 기간은 1년.\n")
	resp, data := a.req("PUT", "/v1/contexts/team/policy", writeTok, body)
	var put putReply
	json.Unmarshal(data, &put)
	if resp.StatusCode != 201 || !strings.HasPrefix(put.Manifest.Refs[0].Address, "cvk_") {
		t.Fatalf("keyed put: %d %s", resp.StatusCode, data)
	}
	_, data = a.req("POST", "/v1/lookup?from=content", readTok, []byte("새 문서\n\n고객 데이터는 사내 서버 밖으로 반출할 수 없으며, 외부 시스템에는 식별자만 전달한다.\n"))
	var lr lookupReply
	json.Unmarshal(data, &lr)
	if lr.ids() != "team/policy" {
		t.Fatalf("lookup by content with keyed addresses: %s", data)
	}
	_, exported := a.req("GET", "/v1/admin/export", adminTok, nil)

	// Same key, same mapping database: reads through A.
	b := mk("b", keyA, mapping)
	defer b.stop()
	registerAt(t, a)
	if resp, got := b.req("GET", "/v1/contexts/team/policy", readTok, nil); resp.StatusCode != 200 || !bytes.Equal(got, body) {
		t.Fatalf("same key through a peer: %d", resp.StatusCode)
	}
	// Another key: the peer's bytes do not verify against keyed addresses.
	c := mk("c", keyB, mapping)
	defer c.stop()
	if resp, data := c.req("GET", "/v1/contexts/team/policy", readTok, nil); resp.StatusCode != 502 || !strings.Contains(string(data), "address_key") {
		t.Fatalf("other key through a peer: %d %s", resp.StatusCode, data)
	}
	a.stop()

	// Bundles: accepted by a node with the same key, refused with a clear
	// message without it.
	d := mk("d", keyA, filepath.Join(root, "map-d", "m.db"))
	defer d.stop()
	if resp, data := d.req("POST", "/v1/admin/import", adminTok, exported); resp.StatusCode != 200 {
		t.Fatalf("import with the same key: %d %s", resp.StatusCode, data)
	}
	if resp, got := d.req("GET", "/v1/contexts/team/policy", readTok, nil); resp.StatusCode != 200 || !bytes.Equal(got, body) {
		t.Fatalf("after import: %d", resp.StatusCode)
	}
	e := mk("e", "", filepath.Join(root, "map-e", "m.db"))
	defer e.stop()
	if resp, data := e.req("POST", "/v1/admin/import", adminTok, exported); resp.StatusCode != 400 || !strings.Contains(string(data), "address_key") {
		t.Fatalf("import without the key: %d %s", resp.StatusCode, data)
	}
	_ = model.ErrNotFound
}
