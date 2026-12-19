// Package api serves the CtxVault HTTP API. The same handler runs on the
// plain HTTP listener, the HTTPS listener, or both.
//
//	PUT    /v1/contexts/{ns}/{id}           store a context (body = the bytes)
//	POST   /v1/contexts/{ns}                store a context under a new id
//	GET    /v1/contexts/{ns}/{id}           the bytes (Range and If-None-Match work)
//	HEAD   /v1/contexts/{ns}/{id}           headers only
//	GET    /v1/contexts/{ns}/{id}/manifest  head and chunk addresses as JSON
//	GET    /v1/contexts/{ns}/{id}/related   every other context sharing an address with it, with content
//	DELETE /v1/contexts/{ns}/{id}           remove the mapping
//	GET    /v1/contexts/{ns}?after=&limit=  list heads in id order
//	GET    /v1/chunks/{address}             one chunk held by this node
//	PUT    /v1/chunks                       store one chunk, returns its address
//	POST   /v1/lookup                       every context sharing at least one of the given addresses
//	GET    /v1/chunks/{address}/contexts    every context that uses one address
//	GET    /v1/nodes                        registered nodes
//	GET    /v1/backends                     databases, health and object names (admin)
//	POST   /v1/admin/gc?dry_run=true        garbage-collect unreferenced chunks (admin)
//	GET    /v1/admin/export?namespace=      bundle of contexts, chunks and address maps (admin)
//	POST   /v1/admin/import                 read a bundle into this node (admin)
//	POST   /v1/admin/readdress?dry_run=     remake addresses under the current address key (admin)
//	GET    /v1/version                      build, contract versions and drivers
//	GET    /healthz, /readyz, /metrics
package api

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/snclabs/ctxvault/internal/access"
	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/bundle"
	"github.com/snclabs/ctxvault/internal/chunker"
	"github.com/snclabs/ctxvault/internal/chunkstore"
	"github.com/snclabs/ctxvault/internal/metrics"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/vault"
	"github.com/snclabs/ctxvault/internal/version"
)

// Roles, in increasing order of power.
const (
	RoleRead  = "read"
	RoleWrite = "write"
	RoleAdmin = "admin"
)

var rank = map[string]int{RoleRead: 1, RoleWrite: 2, RoleAdmin: 3}

// Token is an accepted bearer token.
type Token struct {
	Name, Role, Value string
}

// Options configure the handler.
type Options struct {
	AuthRequired        bool
	Tokens              []Token
	MaxBodyBytes        int64
	MaxConcurrent       int
	MaxList             int
	AllowClientChunking bool
	WritePolicy         string // readiness follows it: all, primary or any
	// Access, when not open, admits only listed client addresses.
	Access             *access.List
	HealthFromAnywhere bool
	Logger             *slog.Logger
	Metrics            *metrics.Registry
}

// Server is the HTTP handler.
type Server struct {
	v   *vault.Vault
	opt Options
	sem chan struct{}
	log *slog.Logger
	m   *metrics.Registry
	mux *http.ServeMux
}

// New builds the handler.
func New(v *vault.Vault, opt Options) *Server {
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	if opt.Metrics == nil {
		opt.Metrics = metrics.New()
	}
	if opt.MaxConcurrent <= 0 {
		opt.MaxConcurrent = 256
	}
	if opt.MaxList <= 0 {
		opt.MaxList = 1000
	}
	s := &Server{v: v, opt: opt, sem: make(chan struct{}, opt.MaxConcurrent), log: opt.Logger, m: opt.Metrics, mux: http.NewServeMux()}
	s.routes()
	return s
}

func (s *Server) routes() {
	h := func(pattern, role string, f func(http.ResponseWriter, *http.Request, *principal)) {
		s.mux.Handle(pattern, s.wrap(pattern, role, f))
	}
	h("PUT /v1/contexts/{ns}/{id}", RoleWrite, s.putContext)
	h("POST /v1/contexts/{ns}", RoleWrite, s.putContext)
	h("GET /v1/contexts/{ns}/{id}", RoleRead, s.getContext)
	h("HEAD /v1/contexts/{ns}/{id}", RoleRead, s.getContext)
	h("GET /v1/contexts/{ns}/{id}/manifest", RoleRead, s.getManifest)
	h("GET /v1/contexts/{ns}/{id}/related", RoleRead, s.related)
	h("DELETE /v1/contexts/{ns}/{id}", RoleWrite, s.deleteContext)
	h("GET /v1/contexts/{ns}", RoleRead, s.listContexts)
	h("GET /v1/chunks/{addr}", RoleRead, s.getChunk)
	h("HEAD /v1/chunks/{addr}", RoleRead, s.getChunk)
	h("PUT /v1/chunks", RoleWrite, s.putChunk)
	h("GET /v1/nodes", RoleRead, s.nodes)
	h("POST /v1/lookup", RoleRead, s.lookup)
	h("GET /v1/chunks/{addr}/contexts", RoleRead, s.chunkContexts)
	h("GET /v1/backends", RoleAdmin, s.backends)
	h("POST /v1/admin/gc", RoleAdmin, s.gc)
	h("GET /v1/admin/export", RoleAdmin, s.export)
	h("POST /v1/admin/import", RoleAdmin, s.importBundle)
	h("POST /v1/admin/readdress", RoleAdmin, s.readdress)
	h("GET /v1/version", "", s.version)
	h("GET /metrics", RoleRead, s.metrics)
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	s.mux.HandleFunc("GET /readyz", s.ready)
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" "+r.URL.Path)
	})
}

// ServeHTTP implements http.Handler. The client address is checked against
// the allow list before anything else, including authentication.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.opt.Access.Open() && !(s.opt.HealthFromAnywhere && (r.URL.Path == "/healthz" || r.URL.Path == "/readyz")) {
		client, ok := s.opt.Access.Client(r)
		if !ok || !s.opt.Access.Allowed(client) {
			s.m.Inc("ctxvault_access_denied_total", "Requests and connections refused by the allow list.", 1, "where", "request")
			s.log.Warn("request from an address that is not allowed", "client", client.String(), "remote", r.RemoteAddr, "path", r.URL.Path)
			writeErr(w, http.StatusForbidden, "forbidden_source", "this address is not allowed to use this server (server.access.allow)")
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

type principal struct{ name, role string }

func (s *Server) authenticate(r *http.Request) (*principal, bool) {
	if !s.opt.AuthRequired && len(s.opt.Tokens) == 0 {
		return &principal{name: "anonymous", role: RoleAdmin}, true
	}
	h := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(h, "Bearer ")
	if !ok || tok == "" {
		if !s.opt.AuthRequired {
			return &principal{name: "anonymous", role: RoleAdmin}, true
		}
		return nil, false
	}
	var found *principal
	for _, t := range s.opt.Tokens {
		// Compare against every token so that timing does not reveal which matched.
		if subtle.ConstantTimeCompare([]byte(tok), []byte(t.Value)) == 1 {
			found = &principal{name: t.Name, role: t.Role}
		}
	}
	return found, found != nil
}

type statusWriter struct {
	http.ResponseWriter
	status int
	n      int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.n += int64(n)
	return n, err
}

func (s *Server) wrap(route, role string, f func(http.ResponseWriter, *http.Request, *principal)) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		start := time.Now()
		w := &statusWriter{ResponseWriter: rw}
		p := &principal{name: "-"}
		defer func() {
			if w.status == 0 {
				w.status = http.StatusOK
			}
			code := strconv.Itoa(w.status)
			s.m.Inc("ctxvault_http_requests_total", "HTTP requests by route and status.", 1, "route", route, "code", code)
			s.m.Observe("ctxvault_http_request_seconds", "HTTP request duration by route.", time.Since(start), "route", route)
			s.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", w.status, "bytes", w.n,
				"ms", time.Since(start).Milliseconds(), "token", p.name, "remote", r.RemoteAddr, "tls", r.TLS != nil)
		}()
		if role != "" {
			got, ok := s.authenticate(r)
			if !ok {
				w.Header().Set("WWW-Authenticate", `Bearer realm="ctxvault"`)
				writeErr(w, http.StatusUnauthorized, "unauthorized", "a valid bearer token is required")
				return
			}
			p = got
			if rank[p.role] < rank[role] {
				writeErr(w, http.StatusForbidden, "forbidden", fmt.Sprintf("token %q has role %s; this needs %s", p.name, p.role, role))
				return
			}
		}
		select {
		case s.sem <- struct{}{}:
			defer func() { <-s.sem }()
		case <-time.After(2 * time.Second):
			w.Header().Set("Retry-After", "1")
			writeErr(w, http.StatusServiceUnavailable, "busy", "too many requests in progress (limits.max_concurrent_requests)")
			return
		case <-r.Context().Done():
			return
		}
		f(w, r, p)
	})
}

type apiError struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Details map[string]string `json:"details,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": apiError{Code: code, Message: msg}})
}

// fail maps service errors to HTTP statuses.
func (s *Server) fail(w http.ResponseWriter, err error) {
	var be *vault.BackendError
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, model.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", "no such context")
	case errors.As(err, &mbe), errors.Is(err, vault.ErrTooLarge):
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large", err.Error())
	case errors.Is(err, vault.ErrTooMany):
		writeErr(w, http.StatusRequestEntityTooLarge, "too_many_chunks", err.Error())
	case errors.Is(err, chunkstore.ErrFull):
		writeErr(w, http.StatusInsufficientStorage, "store_full", err.Error())
	case errors.As(err, &be):
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": apiError{Code: "mapping_write_failed", Message: err.Error(), Details: be.Results}})
	case errors.Is(err, vault.ErrUnreadable), errors.Is(err, chunkstore.ErrCorrupt):
		writeErr(w, http.StatusBadGateway, "chunk_unavailable", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeErr(w, http.StatusGatewayTimeout, "timeout", err.Error())
	case isInvalid(err):
		writeErr(w, http.StatusBadRequest, "invalid", err.Error())
	default:
		s.log.Error("request failed", "error", err)
		writeErr(w, http.StatusBadGateway, "backend_error", err.Error())
	}
}

func isInvalid(err error) bool {
	m := err.Error()
	for _, p := range []string{"namespace ", "id ", "label", "content type", "chunk sizes", "unknown chunking", "at most"} {
		if strings.HasPrefix(m, p) {
			return true
		}
	}
	return false
}

func (s *Server) putContext(w http.ResponseWriter, r *http.Request, p *principal) {
	q := r.URL.Query()
	req := vault.PutRequest{Namespace: r.PathValue("ns"), ID: r.PathValue("id"), ContentType: r.Header.Get("Content-Type")}
	if q.Get("strategy") != "" || q.Get("min") != "" || q.Get("target") != "" || q.Get("max") != "" {
		if !s.opt.AllowClientChunking {
			writeErr(w, http.StatusBadRequest, "invalid", "chunking parameters are disabled on this server (chunking.allow_client_override)")
			return
		}
		req.Chunking.Strategy = q.Get("strategy")
		for name, dst := range map[string]*int{"min": &req.Chunking.Min, "target": &req.Chunking.Target, "max": &req.Chunking.Max} {
			if v := q.Get(name); v != "" {
				n, err := strconv.Atoi(v)
				if err != nil || n <= 0 {
					writeErr(w, http.StatusBadRequest, "invalid", name+" must be a positive number of bytes")
					return
				}
				*dst = n
			}
		}
	}
	for _, l := range q["label"] {
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			writeErr(w, http.StatusBadRequest, "invalid", "label must be key=value")
			return
		}
		if req.Labels == nil {
			req.Labels = map[string]string{}
		}
		req.Labels[k] = v
	}
	body := http.MaxBytesReader(w, r.Body, s.opt.MaxBodyBytes)
	data, err := io.ReadAll(body)
	if err != nil {
		s.fail(w, err)
		return
	}
	req.Data = data
	res, err := s.v.Put(r.Context(), req)
	if err != nil {
		var be *vault.BackendError
		if errors.As(err, &be) && res != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": apiError{Code: "mapping_write_failed", Message: err.Error(), Details: be.Results}, "manifest": res.Manifest})
			return
		}
		s.fail(w, err)
		return
	}
	w.Header().Set("Location", "/v1/contexts/"+res.Manifest.Namespace+"/"+res.Manifest.ID)
	w.Header().Set("ETag", `"`+res.Manifest.Root+`"`)
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) getContext(w http.ResponseWriter, r *http.Request, p *principal) {
	m, src, err := s.v.Manifest(r.Context(), r.PathValue("ns"), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	etag := `"` + m.Root + `"`
	hdr := w.Header()
	hdr.Set("ETag", etag)
	hdr.Set("Accept-Ranges", "bytes")
	hdr.Set("X-Ctxvault-Version", strconv.FormatInt(m.Version, 10))
	hdr.Set("X-Ctxvault-Root", m.Root)
	hdr.Set("X-Ctxvault-Chunks", strconv.Itoa(len(m.Refs)))
	hdr.Set("X-Ctxvault-Backend", src)
	ct := m.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	hdr.Set("Content-Type", ct)
	if match := r.Header.Get("If-None-Match"); match != "" && (match == etag || match == "*") {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	offset, length, partial, ok := parseRange(r.Header.Get("Range"), m.Bytes)
	if !ok {
		hdr.Set("Content-Range", "bytes */"+strconv.FormatInt(m.Bytes, 10))
		writeErr(w, http.StatusRequestedRangeNotSatisfiable, "bad_range", "the range is outside the context")
		return
	}
	if err := s.v.Prepare(r.Context(), m); err != nil {
		s.fail(w, err)
		return
	}
	hdr.Set("Content-Length", strconv.FormatInt(length, 10))
	if partial {
		hdr.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, m.Bytes))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		return
	}
	if err := s.v.WriteTo(r.Context(), m, w, offset, length); err != nil {
		s.log.Error("streaming a context failed after the header was sent", "namespace", m.Namespace, "id", m.ID, "error", err)
	}
}

// parseRange reads a single "bytes=a-b", "bytes=a-" or "bytes=-n" range.
func parseRange(h string, size int64) (offset, length int64, partial, ok bool) {
	if h == "" {
		return 0, size, false, true
	}
	spec, found := strings.CutPrefix(h, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, size, false, true // unsupported forms: send everything
	}
	a, b, _ := strings.Cut(spec, "-")
	switch {
	case a == "":
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false, false
		}
		n = min(n, size)
		return size - n, n, true, size > 0
	default:
		start, err := strconv.ParseInt(a, 10, 64)
		if err != nil || start < 0 || start >= size {
			return 0, 0, false, false
		}
		end := size - 1
		if b != "" {
			e, err := strconv.ParseInt(b, 10, 64)
			if err != nil || e < start {
				return 0, 0, false, false
			}
			end = min(e, size-1)
		}
		return start, end - start + 1, true, true
	}
}

func (s *Server) getManifest(w http.ResponseWriter, r *http.Request, p *principal) {
	m, src, err := s.v.Manifest(r.Context(), r.PathValue("ns"), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("X-Ctxvault-Backend", src)
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) deleteContext(w http.ResponseWriter, r *http.Request, p *principal) {
	found, results, err := s.v.Delete(r.Context(), r.PathValue("ns"), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	status := http.StatusOK
	if !found {
		status = http.StatusNotFound
	}
	writeJSON(w, status, map[string]any{"deleted": found, "backends": results})
}

func (s *Server) listContexts(w http.ResponseWriter, r *http.Request, p *principal) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeErr(w, http.StatusBadRequest, "invalid", "limit must be a positive number")
			return
		}
		limit = min(n, s.opt.MaxList)
	}
	after := r.URL.Query().Get("after")
	heads, src, err := s.v.List(r.Context(), r.PathValue("ns"), after, limit)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := map[string]any{"contexts": heads, "backend": src}
	if len(heads) == limit {
		out["next"] = heads[len(heads)-1].ID
	}
	if heads == nil {
		out["contexts"] = []model.Head{}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getChunk(w http.ResponseWriter, r *http.Request, p *principal) {
	addr := r.PathValue("addr")
	if !address.Valid(addr) {
		writeErr(w, http.StatusBadRequest, "invalid", "not a chunk address")
		return
	}
	data, err := s.v.Chunk(addr)
	if errors.Is(err, chunkstore.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "this node does not hold the chunk")
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", `"`+addr+`"`)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method == http.MethodHead {
		return
	}
	w.Write(data)
}

func (s *Server) putChunk(w http.ResponseWriter, r *http.Request, p *principal) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, min(s.opt.MaxBodyBytes, chunker.MaxChunk)))
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(data) == 0 {
		writeErr(w, http.StatusBadRequest, "invalid", "empty chunk")
		return
	}
	addr, created, err := s.v.PutChunk(data)
	if err != nil {
		s.fail(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"address": addr, "size": len(data), "created": created})
}

// lookup finds every context whose address map shares at least one address
// with the query. The query is a JSON body {"addresses": [...],
// "namespaces": [...], "include_refs": bool}, or, with ?from=content, any
// bytes, split the way a stored context would be (same strategy and sizes,
// adjustable with strategy/min/target/max) to get the addresses.
func (s *Server) lookup(w http.ResponseWriter, r *http.Request, p *principal) {
	q := r.URL.Query()
	var req struct {
		Addresses      []string `json:"addresses"`
		Namespaces     []string `json:"namespaces"`
		IncludeRefs    bool     `json:"include_refs"`
		IncludeContent *bool    `json:"include_content"` // default true
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.opt.MaxBodyBytes))
	if err != nil {
		s.fail(w, err)
		return
	}
	var fromContent []string
	var query vault.Query
	if q.Get("from") == "content" {
		var co chunker.Options
		co.Strategy = q.Get("strategy")
		for name, dst := range map[string]*int{"min": &co.Min, "target": &co.Target, "max": &co.Max} {
			if v := q.Get(name); v != "" {
				n, err := strconv.Atoi(v)
				if err != nil || n <= 0 {
					writeErr(w, http.StatusBadRequest, "invalid", name+" must be a positive number of bytes")
					return
				}
				*dst = n
			}
		}
		query, err = s.v.QueryOf(body, r.Header.Get("Content-Type"), co)
		if err != nil {
			s.fail(w, err)
			return
		}
		req.Addresses, fromContent = query.Addresses, query.Addresses
		req.Namespaces = q["namespace"]
		req.IncludeRefs = q.Get("include_refs") == "true"
		withContent := q.Get("include_content") != "false"
		req.IncludeContent = &withContent
	} else if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "send {\"addresses\": [...]} as JSON, or any bytes with ?from=content")
		return
	}
	query.Addresses, query.Namespaces, query.WithRefs = req.Addresses, req.Namespaces, req.IncludeRefs
	res, err := s.v.Find(r.Context(), query)
	if err != nil {
		if strings.Contains(err.Error(), "not a chunk address") {
			writeErr(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		s.fail(w, err)
		return
	}
	s.writeMatches(r.Context(), w, res, fromContent, req.IncludeContent == nil || *req.IncludeContent)
}

// writeMatches sends a lookup result. With content, each matching context
// is sent whole, one after the other, so a large result never has to fit
// in memory at once. Text is sent as "content"; other bytes as
// "content_base64".
func (s *Server) writeMatches(ctx context.Context, w http.ResponseWriter, res *vault.LookupResult, queryAddrs []string, withContent bool) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	head := map[string]any{"queried": res.Queried, "queried_sentences": res.QueriedSentences, "scanned": res.Scanned, "count": len(res.Matches)}
	if queryAddrs != nil {
		head["query_addresses"] = queryAddrs
	}
	hb, _ := json.Marshal(head)
	w.Write(hb[:len(hb)-1])
	io.WriteString(w, `,"matches":[`)
	for i, m := range res.Matches {
		if i > 0 {
			io.WriteString(w, ",")
		}
		item := map[string]any{}
		mb, _ := json.Marshal(m)
		json.Unmarshal(mb, &item)
		if withContent {
			data, err := s.v.Content(ctx, m.Namespace, m.ID)
			switch {
			case err != nil:
				item["content_error"] = err.Error()
			case utf8.Valid(data):
				item["content"] = string(data)
				if sh := s.v.SharedSentences(res, data); len(sh) > 0 {
					item["shared_sentences"] = sh
				}
			default:
				item["content_base64"] = base64.StdEncoding.EncodeToString(data)
			}
		}
		b, _ := json.Marshal(item)
		w.Write(b)
	}
	io.WriteString(w, "]}\n")
}

// related answers with every other context that shares at least one
// address with a stored context, the contexts themselves included.
func (s *Server) related(w http.ResponseWriter, r *http.Request, p *principal) {
	q := r.URL.Query()
	m, res, err := s.v.Related(r.Context(), r.PathValue("ns"), r.PathValue("id"), q["namespace"], q.Get("include_refs") == "true")
	if err != nil {
		s.fail(w, err)
		return
	}
	s.writeMatches(r.Context(), w, res, s.v.ContentAddresses(r.Context(), m), q.Get("include_content") != "false")
}

func (s *Server) chunkContexts(w http.ResponseWriter, r *http.Request, p *principal) {
	res, err := s.v.Lookup(r.Context(), []string{r.PathValue("addr")}, r.URL.Query()["namespace"], false)
	if err != nil {
		if strings.Contains(err.Error(), "not a chunk address") {
			writeErr(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		s.fail(w, err)
		return
	}
	s.writeMatches(r.Context(), w, res, nil, r.URL.Query().Get("include_content") != "false")
}

func (s *Server) nodes(w http.ResponseWriter, r *http.Request, p *principal) {
	seen := map[string]model.Node{}
	for _, b := range s.v.Backends() {
		ns, err := b.Nodes(r.Context())
		if err != nil {
			continue
		}
		for _, n := range ns {
			if cur, ok := seen[n.ID]; !ok || n.UpdatedMs > cur.UpdatedMs {
				seen[n.ID] = n
			}
		}
	}
	list := make([]model.Node, 0, len(seen))
	for _, n := range seen {
		list = append(list, n)
	}
	writeJSON(w, http.StatusOK, map[string]any{"self": s.v.Node(), "nodes": list})
}

func (s *Server) backends(w http.ResponseWriter, r *http.Request, p *principal) {
	writeJSON(w, http.StatusOK, map[string]any{"backends": s.v.Status(r.Context()), "store": s.v.Store().Stats(), "node": s.v.Node()})
}

func (s *Server) gc(w http.ResponseWriter, r *http.Request, p *principal) {
	dry := r.URL.Query().Get("dry_run") != "false"
	rep, err := s.v.GC(r.Context(), dry)
	if err != nil {
		writeErr(w, http.StatusConflict, "gc_stopped", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// export streams a bundle of the requested namespaces (all by default).
// Large stores take longer than the usual write timeout, so it is lifted.
func (s *Server) export(w http.ResponseWriter, r *http.Request, p *principal) {
	http.NewResponseController(w).SetWriteDeadline(time.Time{})
	name := fmt.Sprintf("ctxvault-%s-%s.cvb", s.v.Node().ID, time.Now().UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	sum, err := bundle.Export(r.Context(), s.v, w, r.URL.Query()["namespace"])
	if err != nil {
		// Once bytes are sent the status cannot change; the bundle is then
		// incomplete and an import refuses it (no summary, broken archive).
		s.log.Error("export failed", "error", err)
		return
	}
	s.log.Info("export", "namespaces", sum.Namespaces, "contexts", sum.Contexts, "chunks", sum.Chunks, "bytes", sum.ChunkBytes, "token", p.name)
}

// importBundle reads a bundle from the request body. The body size limit
// for contexts does not apply: a bundle holds a whole store.
func (s *Server) importBundle(w http.ResponseWriter, r *http.Request, p *principal) {
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Time{})
	rc.SetWriteDeadline(time.Time{})
	rep, err := bundle.Import(r.Context(), s.v, r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": apiError{Code: "import_failed", Message: err.Error()}, "report": rep})
		return
	}
	s.log.Info("import", "contexts", rep.Contexts, "chunks", rep.Chunks, "new_chunks", rep.NewChunks, "failed", len(rep.Failed), "token", p.name)
	status := http.StatusOK
	if len(rep.Failed) > 0 {
		status = http.StatusMultiStatus
	}
	writeJSON(w, status, rep)
}

// readdress remakes the addresses of contexts stored before the address key
// was set or under an earlier key. A dry run (the default) only counts.
func (s *Server) readdress(w http.ResponseWriter, r *http.Request, p *principal) {
	rc := http.NewResponseController(w)
	rc.SetWriteDeadline(time.Time{})
	rep, err := s.v.Readdress(r.Context(), r.URL.Query()["namespace"], r.URL.Query().Get("dry_run") != "false")
	if err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("readdress", "dry_run", rep.DryRun, "scanned", rep.Scanned, "contexts", rep.Contexts, "chunks", rep.Chunks, "failed", len(rep.Failed), "token", p.name)
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) version(w http.ResponseWriter, r *http.Request, p *principal) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version": version.Version, "commit": version.Commit, "built": version.Date,
		"contracts": map[string]int{"api": version.API, "schema": version.Schema, "chunk_format": version.ChunkFormat, "config": version.Config},
		"drivers":   backend.Drivers(),
	})
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request, p *principal) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	s.m.Write(w)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	st := s.v.Status(ctx)
	ok := 0
	for _, b := range st {
		if b.OK {
			ok++
		}
	}
	ready := ok == len(st)
	switch s.opt.WritePolicy {
	case vault.WritePrimary:
		ready = len(st) > 0 && st[0].OK
	case vault.WriteAny:
		ready = ok > 0
	}
	if !ready {
		w.WriteHeader(http.StatusServiceUnavailable)
		for _, b := range st {
			if !b.OK {
				fmt.Fprintf(w, "%s: %s\n", b.Name, b.Error)
			}
		}
		return
	}
	io.WriteString(w, "ready\n")
}
