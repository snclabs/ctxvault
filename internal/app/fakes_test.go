package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// In-process emulations of the two HTTP-based mapping databases, used when
// no real server is given. They implement the part of each API the built-in
// clients use, including the limits and refusals that matter to them:
// DynamoDB's 400 KB item limit, condition expressions and paged scans;
// the search engines' strict mappings, external versions and the fact that
// a document is searchable only after a refresh. They check the clients'
// logic, not the real services' behaviour.

// ---- DynamoDB ---------------------------------------------------------------

type ddbTable struct {
	hasSort bool
	items   map[string]map[string]map[string]any // "pk\x00sk" -> attribute -> value
}

type fakeDynamo struct {
	mu     sync.Mutex
	tables map[string]*ddbTable
}

func startFakeDynamo(t *testing.T) string {
	f := &fakeDynamo{tables: map[string]*ddbTable{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return "dynamodb://fake:fake@" + strings.TrimPrefix(srv.URL, "http://") + "?region=local&tls=false"
}

func ddbStr(v map[string]any) string {
	if s, ok := v["S"].(string); ok {
		return s
	}
	if s, ok := v["N"].(string); ok {
		return s
	}
	return ""
}

func ddbKey(item map[string]map[string]any) string {
	return ddbStr(item["pk"]) + "\x00" + ddbStr(item["sk"])
}

func ddbSize(item map[string]map[string]any) int {
	n := 0
	for name, v := range item {
		n += len(name)
		if b, ok := v["B"].(string); ok {
			n += base64.StdEncoding.DecodedLen(len(b))
		} else {
			n += len(ddbStr(v))
		}
	}
	return n
}

func ddbFail(w http.ResponseWriter, typ, msg string) {
	w.WriteHeader(http.StatusBadRequest)
	json.NewEncoder(w).Encode(map[string]string{"__type": "com.amazonaws.dynamodb.v20120810#" + typ, "message": msg})
}

func (f *fakeDynamo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=fake/") || r.Header.Get("X-Amz-Date") == "" {
		ddbFail(w, "MissingAuthenticationTokenException", "request is not signed")
		return
	}
	op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "DynamoDB_20120810.")
	var in struct {
		TableName string
		Key       map[string]map[string]any
		Item      map[string]map[string]any
		KeySchema []struct{ AttributeName, KeyType string }

		ConditionExpression, KeyConditionExpression, FilterExpression, ReturnValues string
		ExpressionAttributeValues                                                   map[string]map[string]any
		ExclusiveStartKey                                                           map[string]map[string]any
		Limit                                                                       int
	}
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &in); err != nil {
		ddbFail(w, "SerializationException", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tables[in.TableName]
	if op != "CreateTable" && t == nil {
		ddbFail(w, "ResourceNotFoundException", "Requested resource not found")
		return
	}
	val := func(name string) string { return ddbStr(in.ExpressionAttributeValues[name]) }
	out := map[string]any{}
	switch op {
	case "CreateTable":
		if t != nil {
			ddbFail(w, "ResourceInUseException", "Table already exists")
			return
		}
		f.tables[in.TableName] = &ddbTable{hasSort: len(in.KeySchema) == 2, items: map[string]map[string]map[string]any{}}
	case "DescribeTable":
		keys := []map[string]string{{"AttributeName": "pk", "KeyType": "HASH"}}
		if t.hasSort {
			keys = append(keys, map[string]string{"AttributeName": "sk", "KeyType": "RANGE"})
		}
		out["Table"] = map[string]any{"TableStatus": "ACTIVE", "KeySchema": keys}
	case "GetItem":
		if it := t.items[ddbKey(in.Key)]; it != nil {
			out["Item"] = it
		}
	case "PutItem":
		if ddbSize(in.Item) > 400<<10 {
			ddbFail(w, "ValidationException", "Item size has exceeded the maximum allowed size")
			return
		}
		cur := t.items[ddbKey(in.Item)]
		switch in.ConditionExpression {
		case "":
		case "attribute_not_exists(pk)":
			if cur != nil {
				ddbFail(w, "ConditionalCheckFailedException", "The conditional request failed")
				return
			}
		case "attribute_not_exists(pk) OR ver < :v":
			if cur != nil {
				have, _ := strconv.ParseInt(ddbStr(cur["ver"]), 10, 64)
				want, _ := strconv.ParseInt(val(":v"), 10, 64)
				if !(have < want) {
					ddbFail(w, "ConditionalCheckFailedException", "The conditional request failed")
					return
				}
			}
		default:
			ddbFail(w, "ValidationException", "fake: unsupported condition "+in.ConditionExpression)
			return
		}
		t.items[ddbKey(in.Item)] = in.Item
	case "DeleteItem":
		k := ddbKey(in.Key)
		if in.ReturnValues == "ALL_OLD" && t.items[k] != nil {
			out["Attributes"] = t.items[k]
		}
		delete(t.items, k)
	case "Query", "Scan":
		keys := make([]string, 0, len(t.items))
		for k := range t.items {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		start := ""
		if in.ExclusiveStartKey != nil {
			start = ddbKey(in.ExclusiveStartKey)
		}
		match := func(it map[string]map[string]any) bool {
			pk, sk := ddbStr(it["pk"]), ddbStr(it["sk"])
			switch op + ":" + in.KeyConditionExpression + in.FilterExpression {
			case "Query:pk = :p":
				return pk == val(":p")
			case "Query:pk = :p AND sk > :a":
				return pk == val(":p") && sk > val(":a")
			case "Scan:begins_with(pk, :n)":
				return strings.HasPrefix(pk, val(":n"))
			case "Scan:sk = :h":
				return sk == val(":h")
			}
			panic("fake dynamodb: unsupported expression " + in.KeyConditionExpression + in.FilterExpression)
		}
		// A scan evaluates at most 7 items per call, a query returns at most
		// Limit (or 100) matches, so the clients' paging is exercised.
		items := []map[string]map[string]any{}
		evaluated := 0
		for _, k := range keys {
			if start != "" && k <= start {
				continue
			}
			it := t.items[k]
			evaluated++
			if match(it) {
				items = append(items, it)
			}
			limit := 100
			if in.Limit > 0 {
				limit = in.Limit
			}
			if op == "Scan" && evaluated == 7 || op == "Query" && len(items) == limit {
				if k != keys[len(keys)-1] {
					out["LastEvaluatedKey"] = map[string]any{"pk": it["pk"], "sk": it["sk"]}
				}
				break
			}
		}
		out["Items"] = items
	default:
		ddbFail(w, "UnknownOperationException", "fake: "+op)
		return
	}
	json.NewEncoder(w).Encode(out)
}

// ---- Elasticsearch / OpenSearch ---------------------------------------------

type esDoc struct {
	source  map[string]any
	version int64
	visible bool // searchable: set by a refresh
}

type esIndex struct {
	mappings map[string]any
	docs     map[string]*esDoc
}

type fakeSearch struct {
	mu      sync.Mutex
	indexes map[string]*esIndex
}

func startFakeSearch(t *testing.T) string {
	f := &fakeSearch{indexes: map[string]*esIndex{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv.URL
}

func esFail(w http.ResponseWriter, status int, typ string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"type":%q},"status":%d}`, typ, status)
}

func (f *fakeSearch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if parts[0] == "" {
		io.WriteString(w, `{"version":{"number":"fake"}}`)
		return
	}
	idx := f.indexes[parts[0]]
	body, _ := io.ReadAll(r.Body)
	q := r.URL.Query()
	switch {
	case len(parts) == 1 && r.Method == http.MethodHead:
		if idx == nil {
			w.WriteHeader(http.StatusNotFound)
		}
	case len(parts) == 1 && r.Method == http.MethodPut:
		if idx != nil {
			esFail(w, 400, "resource_already_exists_exception")
			return
		}
		var in struct {
			Mappings map[string]any `json:"mappings"`
		}
		json.Unmarshal(body, &in)
		f.indexes[parts[0]] = &esIndex{mappings: in.Mappings, docs: map[string]*esDoc{}}
		io.WriteString(w, `{"acknowledged":true}`)
	case idx == nil:
		esFail(w, 404, "index_not_found_exception")
	case len(parts) == 2 && parts[1] == "_mapping":
		json.NewEncoder(w).Encode(map[string]any{parts[0]: map[string]any{"mappings": idx.mappings}})
	case len(parts) == 3 && parts[1] == "_doc" && r.Method == http.MethodPut:
		var src map[string]any
		if err := json.Unmarshal(body, &src); err != nil {
			esFail(w, 400, "mapper_parsing_exception")
			return
		}
		if idx.mappings["dynamic"] == "strict" {
			props, _ := idx.mappings["properties"].(map[string]any)
			for k := range src {
				if _, ok := props[k]; !ok {
					esFail(w, 400, "strict_dynamic_mapping_exception: "+k)
					return
				}
			}
		}
		cur := idx.docs[parts[2]]
		ver := int64(1)
		if cur != nil {
			ver = cur.version + 1
		}
		if v := q.Get("version"); v != "" {
			if q.Get("version_type") != "external" {
				esFail(w, 400, "action_request_validation_exception")
				return
			}
			ver, _ = strconv.ParseInt(v, 10, 64)
			if cur != nil && ver <= cur.version {
				esFail(w, 409, "version_conflict_engine_exception")
				return
			}
		}
		refresh := q.Get("refresh")
		idx.docs[parts[2]] = &esDoc{source: src, version: ver, visible: refresh == "true" || refresh == "wait_for"}
		io.WriteString(w, `{"result":"updated"}`)
	case len(parts) == 3 && parts[1] == "_doc" && r.Method == http.MethodGet:
		d := idx.docs[parts[2]]
		if d == nil {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"found":false}`)
			return
		}
		src := d.source
		if inc := q.Get("_source_includes"); inc != "" {
			src = map[string]any{}
			for _, k := range strings.Split(inc, ",") {
				if v, ok := d.source[k]; ok {
					src[k] = v
				}
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"found": true, "_source": src})
	case len(parts) == 3 && parts[1] == "_doc" && r.Method == http.MethodDelete:
		if idx.docs[parts[2]] == nil {
			esFail(w, 404, "not_found")
			return
		}
		delete(idx.docs, parts[2])
		io.WriteString(w, `{"result":"deleted"}`)
	case len(parts) == 2 && parts[1] == "_search":
		var in struct {
			Size   int `json:"size"`
			Query  map[string]any
			Sort   []map[string]string
			After  []any `json:"search_after"`
			Source any   `json:"_source"`
		}
		json.Unmarshal(body, &in)
		keep := func(src map[string]any) bool {
			term := func(t any) bool {
				for k, v := range t.(map[string]any) {
					if fmt.Sprint(src[k]) != fmt.Sprint(v) {
						return false
					}
				}
				return true
			}
			if in.Query == nil {
				return true
			}
			if t, ok := in.Query["term"]; ok {
				return term(t)
			}
			for _, fl := range in.Query["bool"].(map[string]any)["filter"].([]any) {
				m := fl.(map[string]any)
				if t, ok := m["term"]; ok && !term(t) {
					return false
				}
				if rg, ok := m["range"]; ok {
					for k, c := range rg.(map[string]any) {
						if !(fmt.Sprint(src[k]) > fmt.Sprint(c.(map[string]any)["gt"])) {
							return false
						}
					}
				}
			}
			return true
		}
		type hit struct {
			Source map[string]any `json:"_source"`
			Sort   []any          `json:"sort,omitempty"`
		}
		var hits []hit
		for _, d := range idx.docs {
			if !d.visible || !keep(d.source) {
				continue
			}
			h := hit{Source: map[string]any{}}
			for _, s := range in.Sort {
				for field := range s {
					h.Sort = append(h.Sort, fmt.Sprint(d.source[field]))
				}
			}
			for k, v := range d.source {
				h.Source[k] = v
			}
			switch sel := in.Source.(type) {
			case map[string]any:
				for _, ex := range sel["excludes"].([]any) {
					delete(h.Source, ex.(string))
				}
			case []any:
				h.Source = map[string]any{}
				for _, inc := range sel {
					if v, ok := d.source[inc.(string)]; ok {
						h.Source[inc.(string)] = v
					}
				}
			}
			hits = append(hits, h)
		}
		less := func(a, b []any) bool {
			for i := range a {
				if a[i] != b[i] {
					return a[i].(string) < b[i].(string)
				}
			}
			return false
		}
		sort.Slice(hits, func(i, j int) bool { return less(hits[i].Sort, hits[j].Sort) })
		if in.After != nil {
			after := make([]any, len(in.After))
			for i, v := range in.After {
				after[i] = fmt.Sprint(v)
			}
			n := 0
			for _, h := range hits {
				if less(after, h.Sort) {
					hits[n] = h
					n++
				}
			}
			hits = hits[:n]
		}
		if in.Size > 0 && len(hits) > in.Size {
			hits = hits[:in.Size]
		}
		if hits == nil {
			hits = []hit{}
		}
		json.NewEncoder(w).Encode(map[string]any{"hits": map[string]any{"hits": hits}})
	default:
		esFail(w, 400, "fake: unsupported "+r.Method+" "+r.URL.Path)
	}
}
