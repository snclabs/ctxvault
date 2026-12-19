package app

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/config"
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
	for _, kind := range contractKinds {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			c := newConfig(t, filepath.Join(dir, "data"), filepath.Join(dir, "map", "m.db"))
			if kind != "sqlite" {
				dsn := dsnFor(t, kind)
				if dsn == "" {
					t.Skipf("NOT RUN: set CTXVAULT_TEST_%s_DSN", strings.ToUpper(kind))
				}
				c.Mapping.Backends[0].Kind, c.Mapping.Backends[0].DSN, c.Mapping.Backends[0].Prefix = kind, dsn, randPrefix()
				if kind == "cassandra" {
					c.Mapping.Backends[0].Schema = "ctxvault_test"
				}
				c.Mapping.Backends[0].Timeout = config.Duration(60e9)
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
			has := map[string]bool{}
			for _, q := range rc.QueryAddresses {
				has[q] = true
			}
			if resp.StatusCode != 200 || rc.ids() != "one/b" || !has[addr('4')] || !has[addr('8')] {
				t.Fatalf("by content: %d %s", resp.StatusCode, rc.ids())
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

// Stored as contexts, queried with a context, answered with contexts: a
// paragraph shared by documents with different surroundings links them.
func TestRelatedContexts(t *testing.T) {
	shared := "고객 데이터는 사내 서버 밖으로 반출할 수 없으며, 외부 시스템에는 식별자만 전달한다.\n\n"
	notes := "백업은 하루 두 번, 서로 다른 데이터센터 두 곳에 보관한다.\n\n"
	docs := map[string]string{
		"policy": "# 보안 정책 v3\n\n제1조 목적. 이 정책은 AI 서비스의 데이터 취급 기준을 정한다.\n\n" + shared + "제3조 보관 기간은 1년으로 한다.\n",
		// notes is the last paragraph here, ending with a single line end.
		"rag":    "RAG 파이프라인 설계 메모. 검색 대상 문서는 매일 새벽에 갱신한다.\n\n" + shared + strings.TrimSuffix(notes, "\n"),
		"minute": "회의록 2026-12-18. 데이터팀과 인프라팀 참석.\n\n" + notes + "다음 회의는 1월 둘째 주.",
		"other":  "점심 메뉴 투표 결과: 김치찌개가 1위를 했다.\n\n다음 주에는 비빔밥.",
	}
	for _, kind := range contractKinds {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			c := newConfig(t, filepath.Join(dir, "data"), filepath.Join(dir, "map", "m.db"))
			if kind != "sqlite" {
				dsn := dsnFor(t, kind)
				if dsn == "" {
					t.Skipf("NOT RUN: set CTXVAULT_TEST_%s_DSN", strings.ToUpper(kind))
				}
				c.Mapping.Backends[0].Kind, c.Mapping.Backends[0].DSN, c.Mapping.Backends[0].Prefix = kind, dsn, randPrefix()
				if kind == "cassandra" {
					c.Mapping.Backends[0].Schema = "ctxvault_test"
				}
				c.Mapping.Backends[0].Timeout = config.Duration(60e9)
			}
			if fs := c.Check(KindOK); len(fs) > 0 {
				t.Fatal(fs)
			}
			n := start(t, c)
			defer n.stop()
			for id, body := range docs {
				if resp, data := n.req("PUT", "/v1/contexts/team/"+id, writeTok, []byte(body), "Content-Type", "text/markdown"); resp.StatusCode != 201 {
					t.Fatalf("store %s: %d %s", id, resp.StatusCode, data)
				}
			}
			// A context stored the old way (greedy text chunks) is still found
			// by a query holding the same text.
			legacy := "레거시 문서.\n\n" + shared
			if resp, _ := n.req("PUT", "/v1/contexts/team/legacy?strategy=text", writeTok, []byte(legacy)); resp.StatusCode != 201 {
				t.Fatal("store legacy")
			}
			decode := func(data []byte) lookupReply {
				var r lookupReply
				if err := json.Unmarshal(data, &r); err != nil {
					t.Fatalf("reply: %v: %s", err, data)
				}
				return r
			}
			// Query with a new context that was never stored.
			query := "새 계약서 초안. 아래 조항을 그대로 따른다.\n\n" + shared + "서명란."
			resp, data := n.req("POST", "/v1/lookup?from=content", readTok, []byte(query), "Content-Type", "text/plain")
			r := decode(data)
			// The context stored with the earlier text strategy shares no
			// chunk with the query, but it shares the sentence.
			if resp.StatusCode != 200 || r.ids() != "team/legacy,team/policy,team/rag" {
				t.Fatalf("query with a new context: %d %s", resp.StatusCode, r.ids())
			}
			for _, m := range r.Matches {
				if m.ID == "legacy" {
					continue
				}
				if m.Content == nil || *m.Content != docs[m.ID] {
					t.Fatalf("result %s does not carry the stored context", m.ID)
				}
			}
			// The same text as the legacy context finds it too.
			_, data = n.req("POST", "/v1/lookup?from=content", readTok, []byte(legacy))
			if r := decode(data); !strings.Contains(r.ids(), "team/legacy") {
				t.Fatalf("legacy context not found: %s", r.ids())
			}
			// Related contexts of stored contexts, without themselves.
			for id, want := range map[string]string{"policy": "team/legacy,team/rag", "rag": "team/legacy,team/minute,team/policy", "minute": "team/rag", "other": ""} {
				resp, data := n.req("GET", "/v1/contexts/team/"+id+"/related", readTok, nil)
				if r := decode(data); resp.StatusCode != 200 || r.ids() != want {
					t.Fatalf("related to %s: %d %q, want %q", id, resp.StatusCode, r.ids(), want)
				}
			}
			if resp, _ := n.req("GET", "/v1/contexts/team/none/related", readTok, nil); resp.StatusCode != 404 {
				t.Fatalf("related to a missing context: %d", resp.StatusCode)
			}
		})
	}
}
