package app

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/config"
)

type relReply struct {
	Count   int `json:"count"`
	Matches []struct {
		ID               string   `json:"id"`
		Matched          []string `json:"matched"`
		MatchedSentences int      `json:"matched_sentences"`
		Shared           []string `json:"shared_sentences"`
		Content          string   `json:"content"`
	} `json:"matches"`
}

func (r relReply) ids() string {
	var s []string
	for _, m := range r.Matches {
		s = append(s, m.ID)
	}
	return strings.Join(s, ",")
}

// One shared sentence is enough: contexts whose paragraphs all differ are
// still related when a sentence is the same, and the result names it.
func TestRelatedBySentence(t *testing.T) {
	dir := t.TempDir()
	n := start(t, newConfig(t, filepath.Join(dir, "data"), filepath.Join(dir, "map", "m.db")))
	defer n.stop()
	sentence := "고객 데이터는 사내 서버 밖으로 반출할 수 없다."
	docs := map[string]string{
		"policy": "보안 정책 제2조. " + sentence + " 위반 시 징계위원회에 회부한다.\n",
		"faq":    "자주 묻는 질문\n\nQ. 재택근무 때 자료를 내려받아도 되나요? A. 안 됩니다. " + sentence + "\n",
		"menu":   "이번 주 구내식당 식단은 월요일 비빔밥, 화요일 김치찌개입니다.\n",
	}
	for id, body := range docs {
		if resp, data := n.req("PUT", "/v1/contexts/team/"+id, writeTok, []byte(body), "Content-Type", "text/plain"); resp.StatusCode != 201 {
			t.Fatalf("store %s: %d %s", id, resp.StatusCode, data)
		}
	}
	// No paragraph is shared, only the sentence.
	_, data := n.req("GET", "/v1/contexts/team/policy/related", readTok, nil)
	var r relReply
	json.Unmarshal(data, &r)
	if r.ids() != "faq" || len(r.Matches[0].Matched) != 0 || r.Matches[0].MatchedSentences != 1 ||
		len(r.Matches[0].Shared) != 1 || r.Matches[0].Shared[0] != sentence || r.Matches[0].Content != docs["faq"] {
		t.Fatalf("related by sentence: %s", data)
	}
	// A new context as the query, with the sentence laid out differently.
	_, data = n.req("POST", "/v1/lookup?from=content", readTok, []byte("계약 초안 메모:\n> 고객 데이터는  사내 서버 밖으로\t반출할 수 없다.\n서명 전 법무 검토 필요."))
	r = relReply{}
	json.Unmarshal(data, &r)
	if r.ids() != "faq,policy" {
		t.Fatalf("query sharing a sentence: %s", r.ids())
	}
	// Turned off: sentences no longer relate contexts.
	c := newConfig(t, filepath.Join(dir, "data2"), filepath.Join(dir, "map2", "m.db"))
	c.Chunking.SentenceMarks = false
	n2 := start(t, c)
	defer n2.stop()
	for id, body := range docs {
		n2.req("PUT", "/v1/contexts/team/"+id, writeTok, []byte(body))
	}
	_, data = n2.req("GET", "/v1/contexts/team/policy/related", readTok, nil)
	r = relReply{}
	json.Unmarshal(data, &r)
	if r.Count != 0 {
		t.Fatalf("sentence_marks off still related: %s", data)
	}
}

// An address key can be introduced or changed after data exists:
// `readdress` remakes the addresses, old chunks leave with the next garbage
// collection, and a bundle from a store with another key is converted when
// that key is listed as a previous key.
func TestReaddressAndKeyChange(t *testing.T) {
	root := t.TempDir()
	data, mapping := filepath.Join(root, "data"), filepath.Join(root, "map", "m.db")
	body := []byte("# 정책\n\n고객 데이터는 사내 서버 밖으로 반출할 수 없다.\n\n보관 기간은 1년으로 한다.\n")
	mk := func(dataDir, mapping, key string, prev ...string) (*node, *config.Config) {
		c := newConfig(t, dataDir, mapping)
		c.Storage.AddressKey, c.Storage.PreviousAddressKeys = key, prev
		c.GC.Grace = config.Duration(0)
		if fs := c.Check(KindOK); len(fs) > 1 || len(fs) == 1 && !strings.Contains(fs[0].Path, "gc.grace") {
			t.Fatal(fs)
		}
		return start(t, c), c
	}
	addrsOf := func(n *node) []string {
		_, d := n.req("GET", "/v1/contexts/team/policy/manifest", readTok, nil)
		var m struct {
			Refs []struct {
				Address string `json:"address"`
			} `json:"refs"`
		}
		json.Unmarshal(d, &m)
		var out []string
		for _, r := range m.Refs {
			out = append(out, r.Address[:4])
		}
		return out
	}
	// 1. Stored without a key.
	n, _ := mk(data, mapping, "")
	if resp, d := n.req("PUT", "/v1/contexts/team/policy", writeTok, body); resp.StatusCode != 201 {
		t.Fatalf("put: %s", d)
	}
	if a := addrsOf(n); a[0] != "cv1_" {
		t.Fatalf("plain addresses expected: %v", a)
	}
	n.stop()

	// 2. A key is set afterwards: old data still reads; readdress converts.
	n, _ = mk(data, mapping, keyA)
	if _, got := n.req("GET", "/v1/contexts/team/policy", readTok, nil); !bytes.Equal(got, body) {
		t.Fatal("plain-addressed context unreadable after setting a key")
	}
	_, d := n.req("POST", "/v1/admin/readdress", adminTok, nil)
	if !strings.Contains(string(d), `"dry_run": true`) || !strings.Contains(string(d), `"contexts_changed": 1`) {
		t.Fatalf("dry run: %s", d)
	}
	_, d = n.req("POST", "/v1/admin/readdress?dry_run=false", adminTok, nil)
	if !strings.Contains(string(d), `"contexts_changed": 1`) {
		t.Fatalf("readdress: %s", d)
	}
	for _, a := range addrsOf(n) {
		if a != "cvk_" {
			t.Fatalf("addresses after readdress: %v", addrsOf(n))
		}
	}
	if _, got := n.req("GET", "/v1/contexts/team/policy", readTok, nil); !bytes.Equal(got, body) {
		t.Fatal("bytes changed by readdress")
	}
	before := n.srv.Vault.Store().Stats().Chunks
	if rep, err := n.srv.Vault.GC(t.Context(), false); err != nil || rep.Removed == 0 {
		t.Fatalf("gc after readdress removed nothing: %+v %v", rep, err)
	}
	if after := n.srv.Vault.Store().Stats().Chunks; after >= before {
		t.Fatalf("old chunks not collected: %d -> %d", before, after)
	}
	_, exported := n.req("GET", "/v1/admin/export", adminTok, nil)
	n.stop()

	// 3. The key is rotated: A becomes a previous key, B the current one.
	n, _ = mk(data, mapping, keyB, keyA)
	_, d = n.req("POST", "/v1/admin/readdress?dry_run=false", adminTok, nil)
	if !strings.Contains(string(d), `"contexts_changed": 1`) {
		t.Fatalf("rotation: %s", d)
	}
	if _, got := n.req("GET", "/v1/contexts/team/policy", readTok, nil); !bytes.Equal(got, body) {
		t.Fatal("bytes changed by key rotation")
	}
	n.srv.Vault.GC(t.Context(), false)
	n.stop()
	// With A removed from the configuration everything still reads under B.
	n, _ = mk(data, mapping, keyB)
	if resp, got := n.req("GET", "/v1/contexts/team/policy", readTok, nil); resp.StatusCode != 200 || !bytes.Equal(got, body) {
		t.Fatalf("after dropping the previous key: %d", resp.StatusCode)
	}
	n.stop()

	// 4. A bundle made under key A imports into a store with key B that
	// lists A as previous: addresses are converted, source chunks removed.
	m, _ := mk(filepath.Join(root, "other"), filepath.Join(root, "map-other", "m.db"), keyB, keyA)
	defer m.stop()
	resp, d := m.req("POST", "/v1/admin/import", adminTok, exported)
	if resp.StatusCode != 200 || !strings.Contains(string(d), `"converted": 1`) {
		t.Fatalf("import with conversion: %d %s", resp.StatusCode, d)
	}
	if _, got := m.req("GET", "/v1/contexts/team/policy", readTok, nil); !bytes.Equal(got, body) {
		t.Fatal("converted import does not read back")
	}
	_, d = m.req("POST", "/v1/admin/readdress", adminTok, nil)
	_ = d
	// Lookups work with the converted, re-marked context.
	_, d = m.req("POST", "/v1/lookup?from=content", readTok, []byte("메모. 고객 데이터는 사내 서버 밖으로 반출할 수 없다. 끝."))
	var r relReply
	json.Unmarshal(d, &r)
	if r.ids() != "policy" {
		t.Fatalf("lookup after converted import: %s", d)
	}
}

// With lookup.cache_ttl the address maps are served from memory, and this
// node's own writes and deletes are visible at once.
func TestLookupCache(t *testing.T) {
	dir := t.TempDir()
	c := newConfig(t, filepath.Join(dir, "data"), filepath.Join(dir, "map", "m.db"))
	c.Lookup.CacheTTL = config.Duration(3600e9)
	n := start(t, c)
	defer n.stop()
	put := func(id, text string) { n.req("PUT", "/v1/contexts/team/"+id, writeTok, []byte(text)) }
	q := func() string {
		_, d := n.req("POST", "/v1/lookup?from=content&include_content=false", readTok, []byte("공통으로 들어가는 문장은 바로 이것이다."))
		var r relReply
		json.Unmarshal(d, &r)
		return r.ids()
	}
	put("a", "첫 문서. 공통으로 들어가는 문장은 바로 이것이다.")
	if got := q(); got != "a" {
		t.Fatalf("first lookup: %q", got)
	}
	put("b", "둘째 문서. 공통으로 들어가는 문장은 바로 이것이다.") // after the cache was filled
	if got := q(); got != "a,b" {
		t.Fatalf("own write not visible through the cache: %q", got)
	}
	put("a", "첫 문서를 바꿨다. 이제 그 문장은 없다.")
	if got := q(); got != "b" {
		t.Fatalf("own replacement not visible: %q", got)
	}
	n.req("DELETE", "/v1/contexts/team/b", writeTok, nil)
	if got := q(); got != "" {
		t.Fatalf("own delete not visible: %q", got)
	}
}
