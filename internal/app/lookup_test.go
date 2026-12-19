package app

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/address"
)

type lookupReply struct {
	Count   int `json:"count"`
	Scanned int `json:"scanned"`
	Matches []struct {
		Namespace string   `json:"namespace"`
		ID        string   `json:"id"`
		Matched   []string `json:"matched"`
		Content   *string  `json:"content"`
		Refs      []struct {
			Address string `json:"address"`
		} `json:"refs"`
	} `json:"matches"`
	QueryAddresses []string `json:"query_addresses"`
}

func (r lookupReply) ids() string {
	var s []string
	for _, m := range r.Matches {
		s = append(s, m.Namespace+"/"+m.ID)
	}
	sort.Strings(s)
	return strings.Join(s, ",")
}

// block returns 1 KiB that fixed-size chunking keeps as one chunk.
func block(c byte) []byte { return bytes.Repeat([]byte{c}, 1024) }

// One shared address is enough: a lookup returns every context whose
// address map contains at least one of the queried addresses, across
// namespaces unless they are limited, on every database available.
func TestLookupAnyOverlap(t *testing.T) {
	for _, kind := range []string{"sqlite", "postgres", "mysql", "redis"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			c := newConfig(t, filepath.Join(dir, "data"), filepath.Join(dir, "map", "m.db"))
			if kind != "sqlite" {
				dsn := os.Getenv("CTXVAULT_TEST_" + strings.ToUpper(kind) + "_DSN")
				if dsn == "" {
					t.Skipf("NOT RUN: set CTXVAULT_TEST_%s_DSN", strings.ToUpper(kind))
				}
				c.Mapping.Backends[0].Kind, c.Mapping.Backends[0].DSN, c.Mapping.Backends[0].Prefix = kind, dsn, randPrefix()
			}
			if fs := c.Check(KindOK); len(fs) > 0 {
				t.Fatal(fs)
			}
			n := start(t, c)
			defer n.stop()
			put := func(ns, id string, parts ...byte) {
				var b []byte
				for _, p := range parts {
					b = append(b, block(p)...)
				}
				if resp, data := n.req("PUT", "/v1/contexts/"+ns+"/"+id+"?strategy=fixed&target=1024", writeTok, b); resp.StatusCode != 201 {
					t.Fatalf("put %s/%s: %d %s", ns, id, resp.StatusCode, data)
				}
			}
			put("one", "a", '1', '2', '3')
			put("one", "b", '3', '4')
			put("one", "c", '5')
			put("one", "e", '6', '7')
			put("two", "d", '1')
			addr := func(c byte) string { return address.Of(block(c)) }
			look := func(body any) lookupReply {
				t.Helper()
				js, _ := json.Marshal(body)
				resp, data := n.req("POST", "/v1/lookup", readTok, js, "Content-Type", "application/json")
				if resp.StatusCode != 200 {
					t.Fatalf("lookup: %d %s", resp.StatusCode, data)
				}
				var r lookupReply
				json.Unmarshal(data, &r)
				return r
			}
			r3 := look(map[string]any{"addresses": []string{addr('3')}})
			if r3.ids() != "one/a,one/b" || r3.Count != 2 {
				t.Fatalf("shared address 3: %s", r3.ids())
			}
			// The result is the contexts themselves: each match carries its bytes.
			for _, m := range r3.Matches {
				want := string(append(block('3'), block('4')...))
				if m.ID == "a" {
					want = string(append(append(block('1'), block('2')...), block('3')...))
				}
				if m.Content == nil || *m.Content != want {
					t.Fatalf("content of %s is missing or wrong", m.ID)
				}
			}
			if r := look(map[string]any{"addresses": []string{addr('3')}, "include_content": false}); r.Count != 2 || r.Matches[0].Content != nil {
				t.Fatalf("include_content false still sent content")
			}
			r := look(map[string]any{"addresses": []string{addr('1'), addr('5'), addr('9')}})
			if r.ids() != "one/a,one/c,two/d" || r.Scanned != 5 {
				t.Fatalf("any of 1, 5, 9 across namespaces: %s (scanned %d)", r.ids(), r.Scanned)
			}
			for _, m := range r.Matches {
				if m.ID == "a" && (len(m.Matched) != 1 || m.Matched[0] != addr('1')) {
					t.Fatalf("matched addresses of a: %v", m.Matched)
				}
			}
			if r := look(map[string]any{"addresses": []string{addr('1'), addr('5')}, "namespaces": []string{"one"}}); r.ids() != "one/a,one/c" {
				t.Fatalf("namespace limit: %s", r.ids())
			}
			if r := look(map[string]any{"addresses": []string{addr('2'), addr('3'), addr('4')}, "include_refs": true}); r.ids() != "one/a,one/b" || len(r.Matches[0].Refs) == 0 {
				t.Fatalf("several shared addresses, with refs: %s", r.ids())
			}
			if r := look(map[string]any{"addresses": []string{addr('9')}}); r.Count != 0 || r.ids() != "" {
				t.Fatalf("no overlap: %s", r.ids())
			}
			// By content: split the way a stored context would be.
			resp, data := n.req("POST", "/v1/lookup?from=content&strategy=fixed&target=1024", readTok, append(block('4'), block('8')...))
			var rc lookupReply
			json.Unmarshal(data, &rc)
			if resp.StatusCode != 200 || rc.ids() != "one/b" || len(rc.QueryAddresses) != 2 {
				t.Fatalf("by content: %d %s", resp.StatusCode, data)
			}
			// One address, as a path.
			resp, data = n.req("GET", "/v1/chunks/"+addr('6')+"/contexts", readTok, nil)
			json.Unmarshal(data, &rc)
			if resp.StatusCode != 200 || rc.ids() != "one/e" {
				t.Fatalf("contexts of one chunk: %d %s", resp.StatusCode, data)
			}
			if resp, _ := n.req("POST", "/v1/lookup", readTok, []byte(`{"addresses":["nope"]}`)); resp.StatusCode != 400 {
				t.Fatalf("bad address: %d", resp.StatusCode)
			}
		})
	}
}

// Inside, the chunk store holds chunks named by their addresses (and the
// node id): no combined maps, no other files.
func TestChunkStoreHoldsOnlyChunks(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	n := start(t, newConfig(t, data, filepath.Join(dir, "map", "m.db")))
	n.req("PUT", "/v1/contexts/demo/x", writeTok, doc(40_000))
	n.req("PUT", "/v1/contexts/demo/y", writeTok, doc(10_000))
	n.stop()
	err := filepath.WalkDir(data, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(data, p)
		switch {
		case rel == "node.id":
		case strings.HasPrefix(filepath.ToSlash(rel), "chunks/") && address.Valid(d.Name()):
		default:
			t.Errorf("unexpected file in the chunk store: %s", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
