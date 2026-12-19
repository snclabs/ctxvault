//go:build !no_elasticsearch

// Package searchstore stores context mappings in Elasticsearch and
// OpenSearch through their REST API, with a built-in HTTP client.
//
// Indexes (lower-case names from the configured template):
//
//	<contexts>  one document per context, id "<ns>:<id>": head fields
//	            (keywords and numbers) and "map", the whole address list as
//	            one binary value (kept in _source, not indexed)
//	<meta>      documents "schema", "node:<id>", "ns:<name>"
//
// Index mappings carry _meta.owner = "ctxvault"; an index without it is
// refused. Writes use external versioning, so the search engine itself
// rejects a version that is not newer than the stored one.
package searchstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/chunkmap"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/naming"
	"github.com/snclabs/ctxvault/internal/version"
)

func init() {
	backend.Register(&backend.Kind{Name: "elasticsearch", Aliases: []string{"opensearch", "elastic"}, New: newStore})
}

type store struct {
	cfg     backend.Config
	base    string
	user    string
	pass    string
	apiKey  string
	refresh string
	http    *http.Client
	shared  naming.Layout
	mu      sync.Mutex
	ready   map[string]string
}

// newStore reads https://user:pass@host:9200 (http:// for clusters without
// TLS). options.api_key sends "Authorization: ApiKey ..." instead of basic
// authentication; options.refresh (false, true, wait_for) is passed on writes.
func newStore(c backend.Config) (backend.Backend, error) {
	u, err := url.Parse(c.DSN)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("backend %q: dsn must look like https://user:password@host:9200", c.Name)
	}
	s := &store{cfg: c, base: u.Scheme + "://" + u.Host + strings.TrimSuffix(u.Path, "/"), apiKey: c.Options["api_key"], ready: map[string]string{}}
	if u.User != nil {
		s.user = u.User.Username()
		s.pass, _ = u.User.Password()
	}
	s.refresh = c.Options["refresh"]
	if s.refresh == "" {
		s.refresh = "wait_for" // a context is listable as soon as it is written
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if t, err := c.TLS.Config(); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	} else if t != nil {
		tr.TLSClientConfig = t
	}
	if c.MaxOpen > 0 {
		tr.MaxConnsPerHost = c.MaxOpen
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	s.http = &http.Client{Transport: tr, Timeout: timeout}
	if s.shared, err = naming.For("elasticsearch", c.Template, c.Prefix, "", false); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	}
	return s, nil
}

type httpError struct {
	Status int
	Body   string
}

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }

func status(err error) int {
	var he *httpError
	if errors.As(err, &he) {
		return he.Status
	}
	return 0
}

func (s *store) do(ctx context.Context, method, path string, in any, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	switch {
	case s.apiKey != "":
		req.Header.Set("Authorization", "ApiKey "+s.apiKey)
	case s.user != "":
		req.SetBasicAuth(s.user, s.pass)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		msg := string(data)
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return &httpError{Status: resp.StatusCode, Body: msg}
	}
	if out != nil && method != http.MethodHead {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (s *store) Layout() map[string]string {
	l := s.shared
	if s.cfg.PerNamespace {
		l, _ = naming.For("elasticsearch", s.cfg.Template, s.cfg.Prefix, "<namespace>", true)
	}
	return map[string]string{"contexts": l.Contexts, "meta": s.shared.Meta + " (also holds nodes)"}
}

func (s *store) Ping(ctx context.Context) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.do(ctx, http.MethodGet, "/", nil, nil)
}

func (s *store) Close() error { return nil }

var contextsMapping = map[string]any{
	"_meta":   map[string]any{"owner": "ctxvault", "schema_version": version.Schema},
	"dynamic": "strict",
	"properties": map[string]any{
		"ns": map[string]string{"type": "keyword"}, "id": map[string]string{"type": "keyword"},
		"ver": map[string]string{"type": "long"}, "root": map[string]string{"type": "keyword"},
		"bytes": map[string]string{"type": "long"}, "count": map[string]string{"type": "integer"},
		"ctype": map[string]string{"type": "keyword"}, "strategy": map[string]string{"type": "keyword"},
		"node": map[string]string{"type": "keyword"}, "created_ms": map[string]string{"type": "long"},
		"updated_ms": map[string]string{"type": "long"},
		"labels":     map[string]any{"type": "object", "enabled": false},
		"map":        map[string]any{"type": "binary"},
	},
}

var metaMapping = map[string]any{
	"_meta":      map[string]any{"owner": "ctxvault", "schema_version": version.Schema},
	"dynamic":    false,
	"properties": map[string]any{"kind": map[string]string{"type": "keyword"}},
}

// index makes sure an index exists and belongs to CtxVault.
func (s *store) index(ctx context.Context, name string, mapping map[string]any) error {
	err := s.do(ctx, http.MethodHead, "/"+name, nil, nil)
	if status(err) == http.StatusNotFound {
		if !s.cfg.AutoCreate {
			return fmt.Errorf("backend %q: index %s does not exist and auto_create is off", s.cfg.Name, name)
		}
		err = s.do(ctx, http.MethodPut, "/"+name, map[string]any{"mappings": mapping}, nil)
		if err != nil && !strings.Contains(err.Error(), "resource_already_exists") {
			return fmt.Errorf("backend %q: creating index %s: %w", s.cfg.Name, name, err)
		}
	} else if err != nil {
		return fmt.Errorf("backend %q: %w", s.cfg.Name, err)
	}
	var m map[string]struct {
		Mappings struct {
			Meta struct {
				Owner   string `json:"owner"`
				Version int    `json:"schema_version"`
			} `json:"_meta"`
		} `json:"mappings"`
	}
	if err := s.do(ctx, http.MethodGet, "/"+name+"/_mapping", nil, &m); err != nil {
		return fmt.Errorf("backend %q: %w", s.cfg.Name, err)
	}
	for _, v := range m {
		if v.Mappings.Meta.Owner != "ctxvault" {
			return fmt.Errorf("backend %q: index %s %w; set another prefix or template", s.cfg.Name, name, backend.ErrForeignObject)
		}
		if v.Mappings.Meta.Version > version.Schema {
			return fmt.Errorf("backend %q: index %s %w (%d; this build writes %d)", s.cfg.Name, name, backend.ErrNewerSchema, v.Mappings.Meta.Version, version.Schema)
		}
		if v.Mappings.Meta.Version < version.Schema {
			return fmt.Errorf("backend %q: index %s %w (%d; this build writes %d): export with the earlier release and import here, or use another prefix", s.cfg.Name, name, backend.ErrOlderSchema, v.Mappings.Meta.Version, version.Schema)
		}
	}
	return nil
}

func (s *store) Open(ctx context.Context) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	if err := s.do(ctx, http.MethodGet, "/", nil, nil); err != nil {
		return fmt.Errorf("backend %q: cannot connect to %s: %w", s.cfg.Name, backend.RedactDSN(s.cfg.DSN), err)
	}
	if err := s.index(ctx, s.shared.Meta, metaMapping); err != nil {
		return err
	}
	if !s.cfg.PerNamespace {
		_, err := s.indexFor(ctx, "")
		return err
	}
	return nil
}

func (s *store) indexFor(ctx context.Context, ns string) (string, error) {
	key := ns
	if !s.cfg.PerNamespace {
		key = ""
	}
	s.mu.Lock()
	name, ok := s.ready[key]
	s.mu.Unlock()
	if ok {
		return name, nil
	}
	name = s.shared.Contexts
	if s.cfg.PerNamespace {
		l, err := naming.For("elasticsearch", s.cfg.Template, s.cfg.Prefix, ns, true)
		if err != nil {
			return "", err
		}
		name = l.Contexts
	}
	if err := s.index(ctx, name, contextsMapping); err != nil {
		return "", err
	}
	if ns != "" {
		if err := s.do(ctx, http.MethodPut, "/"+s.shared.Meta+"/_doc/"+url.PathEscape("ns:"+ns)+"?refresh=true", map[string]string{"kind": "ns", "ns": ns}, nil); err != nil {
			return "", err
		}
	}
	s.mu.Lock()
	s.ready[key] = name
	s.mu.Unlock()
	return name, nil
}

func (s *store) Ensure(ctx context.Context, ns string) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	_, err := s.indexFor(ctx, ns)
	if err == nil && !s.cfg.PerNamespace {
		err = s.do(ctx, http.MethodPut, "/"+s.shared.Meta+"/_doc/"+url.PathEscape("ns:"+ns)+"?refresh=true", map[string]string{"kind": "ns", "ns": ns}, nil)
	}
	return err
}

type ctxDoc struct {
	NS       string            `json:"ns"`
	ID       string            `json:"id"`
	Ver      int64             `json:"ver"`
	Root     string            `json:"root"`
	Bytes    int64             `json:"bytes"`
	Count    int               `json:"count"`
	CType    string            `json:"ctype,omitempty"`
	Strategy string            `json:"strategy"`
	Node     string            `json:"node"`
	Labels   map[string]string `json:"labels,omitempty"`
	Created  int64             `json:"created_ms"`
	Updated  int64             `json:"updated_ms"`
	Map      []byte            `json:"map,omitempty"` // base64 in JSON, as the binary type expects
}

func docPath(index, ns, id string) string {
	return "/" + index + "/_doc/" + url.PathEscape(ns+":"+id)
}

func (d *ctxDoc) head() model.Head {
	return model.Head{Namespace: d.NS, ID: d.ID, Version: d.Ver, Root: d.Root, Bytes: d.Bytes, Chunks: d.Count, ContentType: d.CType,
		Strategy: d.Strategy, Node: d.Node, Labels: d.Labels, CreatedMs: d.Created, UpdatedMs: d.Updated}
}

func (s *store) Put(ctx context.Context, m *model.Manifest) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	idx, err := s.indexFor(ctx, m.Namespace)
	if err != nil {
		return err
	}
	d := ctxDoc{NS: m.Namespace, ID: m.ID, Ver: m.Version, Root: m.Root, Bytes: m.Bytes, Count: len(m.Refs), CType: m.ContentType,
		Strategy: m.Strategy, Node: m.Node, Labels: m.Labels, Created: m.CreatedMs, Updated: m.UpdatedMs}
	var prev struct {
		Found  bool   `json:"found"`
		Source ctxDoc `json:"_source"`
	}
	if err := s.do(ctx, http.MethodGet, docPath(idx, m.Namespace, m.ID)+"?_source_includes=created_ms", nil, &prev); err == nil && prev.Found && prev.Source.Created > 0 {
		d.Created = prev.Source.Created
	}
	if d.Map, err = chunkmap.Binary(m.Refs, m.Marks); err != nil {
		return err
	}
	q := url.Values{"version": {fmt.Sprint(m.Version)}, "version_type": {"external"}}
	if s.refresh != "false" {
		q.Set("refresh", s.refresh)
	}
	err = s.do(ctx, http.MethodPut, docPath(idx, m.Namespace, m.ID)+"?"+q.Encode(), d, nil)
	if status(err) == http.StatusConflict {
		return model.ErrStale
	}
	return err
}

func (s *store) Get(ctx context.Context, ns, id string) (*model.Manifest, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	idx, err := s.indexFor(ctx, ns)
	if err != nil {
		return nil, err
	}
	var out struct {
		Found  bool   `json:"found"`
		Source ctxDoc `json:"_source"`
	}
	err = s.do(ctx, http.MethodGet, docPath(idx, ns, id), nil, &out)
	if status(err) == http.StatusNotFound || err == nil && !out.Found {
		return nil, model.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	refs, marks, err := chunkmap.DecodeBinary(out.Source.Map, out.Source.Bytes)
	if err != nil {
		return nil, fmt.Errorf("backend %q: context %s/%s: %w", s.cfg.Name, ns, id, err)
	}
	return &model.Manifest{Head: out.Source.head(), Refs: refs, Marks: marks}, nil
}

func (s *store) Delete(ctx context.Context, ns, id string) (bool, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	idx, err := s.indexFor(ctx, ns)
	if err != nil {
		return false, err
	}
	path := docPath(idx, ns, id)
	if s.refresh != "false" {
		path += "?refresh=" + url.QueryEscape(s.refresh)
	}
	err = s.do(ctx, http.MethodDelete, path, nil, nil)
	if status(err) == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

type hit struct {
	Source ctxDoc `json:"_source"`
	Sort   []any  `json:"sort"`
}

type searchResult struct {
	Hits struct {
		Hits []hit `json:"hits"`
	} `json:"hits"`
}

func (s *store) List(ctx context.Context, ns, after string, limit int) ([]model.Head, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	idx, err := s.indexFor(ctx, ns)
	if err != nil {
		return nil, err
	}
	filter := []any{map[string]any{"term": map[string]any{"ns": ns}}}
	if after != "" {
		filter = append(filter, map[string]any{"range": map[string]any{"id": map[string]any{"gt": after}}})
	}
	q := map[string]any{"size": limit, "query": map[string]any{"bool": map[string]any{"filter": filter}},
		"sort": []any{map[string]any{"id": "asc"}}, "_source": map[string]any{"excludes": []string{"map"}}}
	var res searchResult
	if err := s.do(ctx, http.MethodPost, "/"+idx+"/_search", q, &res); err != nil {
		return nil, err
	}
	out := make([]model.Head, 0, len(res.Hits.Hits))
	for _, h := range res.Hits.Hits {
		out = append(out, h.Source.head())
	}
	return out, nil
}

func (s *store) Namespaces(ctx context.Context) ([]string, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	var res searchResult
	q := map[string]any{"size": 10000, "query": map[string]any{"term": map[string]any{"kind": "ns"}}}
	if err := s.do(ctx, http.MethodPost, "/"+s.shared.Meta+"/_search?ignore_unavailable=true", q, &res); err != nil {
		return nil, err
	}
	var out []string
	for _, h := range res.Hits.Hits {
		out = append(out, h.Source.NS)
	}
	return out, nil
}

func (s *store) Refs(ctx context.Context, fn func(string) error) error {
	indexes := []string{s.shared.Contexts}
	if s.cfg.PerNamespace {
		indexes = nil
		var res searchResult
		q := map[string]any{"size": 10000, "query": map[string]any{"term": map[string]any{"kind": "ns"}}}
		if err := s.do(ctx, http.MethodPost, "/"+s.shared.Meta+"/_search", q, &res); err != nil {
			return err
		}
		for _, h := range res.Hits.Hits {
			l, err := naming.For("elasticsearch", s.cfg.Template, s.cfg.Prefix, h.Source.NS, true)
			if err != nil {
				return err
			}
			indexes = append(indexes, l.Contexts)
		}
	}
	for _, idx := range indexes {
		var after []any
		for {
			q := map[string]any{"size": 500, "sort": []any{map[string]any{"ns": "asc"}, map[string]any{"id": "asc"}},
				"_source": []string{"bytes", "map"}}
			if after != nil {
				q["search_after"] = after
			}
			var res searchResult
			if err := s.do(ctx, http.MethodPost, "/"+idx+"/_search", q, &res); err != nil {
				return err
			}
			for _, h := range res.Hits.Hits {
				refs, err := chunkmap.FromBinary(h.Source.Map, h.Source.Bytes)
				if err != nil {
					return err
				}
				for _, c := range refs {
					if err := fn(c.Address); err != nil {
						return err
					}
				}
			}
			if len(res.Hits.Hits) < 500 {
				break
			}
			after = res.Hits.Hits[len(res.Hits.Hits)-1].Sort
		}
	}
	return nil
}

func (s *store) RegisterNode(ctx context.Context, n model.Node) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.do(ctx, http.MethodPut, "/"+s.shared.Meta+"/_doc/"+url.PathEscape("node:"+n.ID)+"?refresh=true", map[string]any{"kind": "node", "node": n.ID, "url": n.URL, "updated_ms": n.UpdatedMs}, nil)
}

func (s *store) Nodes(ctx context.Context) ([]model.Node, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	var res struct {
		Hits struct {
			Hits []struct {
				Source struct {
					Node    string `json:"node"`
					URL     string `json:"url"`
					Updated int64  `json:"updated_ms"`
				} `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	q := map[string]any{"size": 1000, "query": map[string]any{"term": map[string]any{"kind": "node"}}}
	if err := s.do(ctx, http.MethodPost, "/"+s.shared.Meta+"/_search", q, &res); err != nil {
		return nil, err
	}
	var out []model.Node
	for _, h := range res.Hits.Hits {
		out = append(out, model.Node{ID: h.Source.Node, URL: h.Source.URL, UpdatedMs: h.Source.Updated})
	}
	return out, nil
}
