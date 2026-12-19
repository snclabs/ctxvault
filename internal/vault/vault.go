// Package vault is the CtxVault service: it splits a context into chunks,
// keeps the chunks in the local chunk store, writes the context's address
// mapping to every configured database, and puts contexts back together,
// fetching chunks that another node wrote from that node.
package vault

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/chunker"
	"github.com/snclabs/ctxvault/internal/chunkstore"
	"github.com/snclabs/ctxvault/internal/marks"
	"github.com/snclabs/ctxvault/internal/metrics"
	"github.com/snclabs/ctxvault/internal/model"
)

// Write policies.
const (
	WriteAll     = "all"     // every database must accept the write
	WritePrimary = "primary" // the first database must; the others are best effort
	WriteAny     = "any"     // at least one database must
)

// Options configure the service.
type Options struct {
	Node            model.Node
	Chunking        chunker.Options
	MaxContextBytes int64
	MaxChunks       int
	WritePolicy     string
	PeerToken       string
	PeerTimeout     time.Duration
	ReplicateOnRead bool
	GCGrace         time.Duration
	// SentenceMarks stores a fingerprint per sentence of text contexts, so
	// that contexts sharing a sentence are related.
	SentenceMarks bool
	MarkMinChars  int
	MaxMarks      int
	// LookupCacheTTL, when positive, keeps the address maps read for lookups
	// in memory that long (never on disk).
	LookupCacheTTL time.Duration
	Logger         *slog.Logger
	Metrics        *metrics.Registry
}

// Named is a configured database.
type Named struct {
	Name string
	Kind string
	backend.Backend
}

// Vault is the service. It is safe for concurrent use.
type Vault struct {
	opt      Options
	store    *chunkstore.Store
	backends []Named
	http     *http.Client
	log      *slog.Logger
	m        *metrics.Registry

	ensured sync.Map // backend name + "/" + namespace -> struct{}

	verMu   sync.Mutex
	lastVer int64

	cacheMu sync.Mutex
	cache   map[string]*nsCache

	nodesMu sync.Mutex
	nodes   map[string]string // node id -> URL
	nodesAt time.Time
}

// Errors returned to callers.
var (
	ErrTooLarge   = errors.New("the context is larger than the configured maximum")
	ErrTooMany    = errors.New("the context has more chunks than the configured maximum")
	ErrUnreadable = errors.New("a chunk of the context cannot be read")
)

// BackendError reports per-database outcomes of a write that did not meet
// the write policy.
type BackendError struct {
	Policy  string
	Results map[string]string
}

func (e *BackendError) Error() string {
	var parts []string
	for _, k := range sortedKeys(e.Results) {
		parts = append(parts, k+": "+e.Results[k])
	}
	return fmt.Sprintf("write policy %q not met: %s", e.Policy, strings.Join(parts, "; "))
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// New creates the service. Backends must already be open.
func New(store *chunkstore.Store, backends []Named, opt Options) *Vault {
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	if opt.Metrics == nil {
		opt.Metrics = metrics.New()
	}
	if opt.WritePolicy == "" {
		opt.WritePolicy = WriteAll
	}
	if opt.PeerTimeout <= 0 {
		opt.PeerTimeout = 30 * time.Second
	}
	v := &Vault{opt: opt, store: store, backends: backends, http: &http.Client{Timeout: opt.PeerTimeout}, log: opt.Logger, m: opt.Metrics, nodes: map[string]string{}}
	v.m.Gauge("ctxvault_chunks_stored", "Chunks in the local chunk store.", func() float64 { return float64(store.Stats().Chunks) })
	v.m.Gauge("ctxvault_chunk_store_bytes", "Bytes used by the local chunk store on disk.", func() float64 { return float64(store.Stats().Bytes) })
	return v
}

// SetPeerTLS replaces the client used to reach other nodes.
func (v *Vault) SetPeerTLS(c *http.Client) { v.http = c }

// Store returns the local chunk store.
func (v *Vault) Store() *chunkstore.Store { return v.store }

// Backends returns the configured databases.
func (v *Vault) Backends() []Named { return v.backends }

// Node returns this node.
func (v *Vault) Node() model.Node { return v.opt.Node }

// nextVersion returns a version in microseconds since 1970 that is larger
// than every version this process issued and than floor.
func (v *Vault) nextVersion(floor int64) int64 {
	v.verMu.Lock()
	defer v.verMu.Unlock()
	n := time.Now().UnixMicro()
	if n <= v.lastVer {
		n = v.lastVer + 1
	}
	if n <= floor {
		n = floor + 1
	}
	v.lastVer = n
	return n
}

func (v *Vault) ensure(ctx context.Context, b Named, ns string) error {
	key := b.Name + "/" + ns
	if _, ok := v.ensured.Load(key); ok {
		return nil
	}
	if err := b.Ensure(ctx, ns); err != nil {
		return err
	}
	v.ensured.Store(key, struct{}{})
	return nil
}

// PutRequest is a context to store.
type PutRequest struct {
	Namespace   string
	ID          string // empty: a new id is generated
	ContentType string
	Labels      map[string]string
	Chunking    chunker.Options // zero fields take the configured defaults
	Data        []byte
}

// PutResult describes a stored context.
type PutResult struct {
	Manifest  *model.Manifest   `json:"manifest"`
	NewChunks int               `json:"new_chunks"`
	Backends  map[string]string `json:"backends"`
	// MarksSampled is true when the context has more sentences than
	// limits.max_marks and only a sample of their marks was kept.
	MarksSampled bool `json:"marks_sampled,omitempty"`
}

// Put stores a context.
func (v *Vault) Put(ctx context.Context, req PutRequest) (*PutResult, error) {
	start := time.Now()
	if req.ID == "" {
		req.ID = model.NewID()
	}
	if err := model.ValidNamespace(req.Namespace); err != nil {
		return nil, err
	}
	if err := model.ValidID(req.ID); err != nil {
		return nil, err
	}
	if err := model.ValidLabels(req.Labels); err != nil {
		return nil, err
	}
	if err := model.ValidContentType(req.ContentType); err != nil {
		return nil, err
	}
	if v.opt.MaxContextBytes > 0 && int64(len(req.Data)) > v.opt.MaxContextBytes {
		return nil, ErrTooLarge
	}
	opt, err := v.chunking(req.Chunking, req.ContentType, req.Data)
	if err != nil {
		return nil, err
	}
	ends := chunker.Split(req.Data, opt)
	if v.opt.MaxChunks > 0 && len(ends) > v.opt.MaxChunks {
		return nil, fmt.Errorf("%w (%d chunks, maximum %d; raise the target chunk size or limits.max_chunks)", ErrTooMany, len(ends), v.opt.MaxChunks)
	}

	// Chunks first: the mapping is written only after every chunk is safely
	// on disk, so a mapping never points at a chunk that does not exist.
	m := &model.Manifest{Head: model.Head{Namespace: req.Namespace, ID: req.ID, ContentType: req.ContentType, Strategy: opt.Strategy,
		Node: v.opt.Node.ID, Labels: req.Labels, Bytes: int64(len(req.Data)), Chunks: len(ends)}}
	newChunks := 0
	addrs := make([]string, len(ends))
	sizes := make([]int64, len(ends))
	prev := 0
	for i, end := range ends {
		addr, created, err := v.store.Put(req.Data[prev:end])
		if err != nil {
			return nil, fmt.Errorf("storing chunk %d: %w", i, err)
		}
		if created {
			newChunks++
		}
		m.Refs = append(m.Refs, model.ChunkRef{Address: addr, Offset: int64(prev), Size: int64(end - prev)})
		addrs[i], sizes[i] = addr, int64(end-prev)
		prev = end
	}
	m.Root = address.Root(addrs, sizes)
	sampled := false
	m.Marks, sampled = v.marksOf(req.Data)
	now := time.Now().UnixMilli()
	m.CreatedMs, m.UpdatedMs = now, now
	v.m.Inc("ctxvault_chunks_written_total", "Chunks written to the local store (new) or found there already (dedup).", uint64(newChunks), "result", "new")
	v.m.Inc("ctxvault_chunks_written_total", "Chunks written to the local store (new) or found there already (dedup).", uint64(len(ends)-newChunks), "result", "dedup")

	results, err := v.writeMapping(ctx, m)
	v.m.Observe("ctxvault_put_seconds", "Time to store a context.", time.Since(start))
	if err != nil {
		return &PutResult{Manifest: m, NewChunks: newChunks, Backends: results, MarksSampled: sampled}, err
	}
	return &PutResult{Manifest: m, NewChunks: newChunks, Backends: results, MarksSampled: sampled}, nil
}

// chunking merges requested options over the configured ones and resolves
// "auto" for the data.
func (v *Vault) chunking(req chunker.Options, contentType string, data []byte) (chunker.Options, error) {
	opt := v.opt.Chunking
	if req.Strategy != "" {
		opt.Strategy = req.Strategy
		if opt.Strategy != v.opt.Chunking.Strategy {
			opt.Min, opt.Target, opt.Max = 0, 0, 0 // the defaults of the requested strategy
		}
	}
	if req.Min > 0 {
		opt.Min = req.Min
	}
	if req.Target > 0 {
		opt.Target = req.Target
	}
	if req.Max > 0 {
		opt.Max = req.Max
	}
	opt.Strategy = chunker.Resolve(opt.Strategy, contentType, data)
	return opt.Normalize()
}

// AddressesOf returns the chunk addresses data would get if it were stored
// with these options, in order and without repeats. Nothing is stored.
func (v *Vault) AddressesOf(data []byte, contentType string, req chunker.Options) ([]string, error) {
	opt, err := v.chunking(req, contentType, data)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	prev := 0
	for _, end := range chunker.Split(data, opt) {
		a := v.store.Addresser().Of(data[prev:end])
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
		prev = end
	}
	return out, nil
}

// QueryAddresses returns the addresses to look up for a context given as a
// query: the chunks it would get under the given options, and also under
// every other strategy contexts may have been stored with (paragraph, text
// and cdc with their default sizes), so that a context stored either way
// is found. Addresses only ever match identical bytes, so the extra
// strategies add reach, not false matches.
func (v *Vault) QueryAddresses(data []byte, contentType string, req chunker.Options) ([]string, error) {
	first, err := v.chunking(req, contentType, data)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, o := range []chunker.Options{first, chunker.Defaults(chunker.Paragraph), chunker.Defaults(chunker.Text), chunker.Defaults(chunker.CDC)} {
		o, err := o.Normalize()
		if err != nil {
			continue
		}
		prev := 0
		for _, end := range chunker.Split(data, o) {
			c := data[prev:end]
			prev = end
			// Separators between paragraphs carry no content and would
			// relate every context to every other one.
			if chunker.Blank(c) {
				continue
			}
			if a := v.store.Addresser().Of(c); !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
		}
	}
	return out, nil
}

// marksOf returns the sentence marks to store with data.
func (v *Vault) marksOf(data []byte) (model.Marks, bool) {
	if !v.opt.SentenceMarks {
		return nil, false
	}
	return marks.Of(v.store.Addresser(), data, marks.Options{MinChars: v.opt.MarkMinChars, Max: v.opt.MaxMarks})
}

// QueryOf returns what to look up for a context given as a query: its
// addresses under every strategy (QueryAddresses) and the marks of all its
// sentences.
func (v *Vault) QueryOf(data []byte, contentType string, req chunker.Options) (Query, error) {
	addrs, err := v.QueryAddresses(data, contentType, req)
	if err != nil {
		return Query{}, err
	}
	q := Query{Addresses: addrs}
	if v.opt.SentenceMarks {
		q.Marks, _ = marks.Of(v.store.Addresser(), data, marks.Options{MinChars: v.opt.MarkMinChars})
	}
	return q, nil
}

// SharedSentences returns the sentences of a matched context's content that
// the query of res also contains, at most 20.
func (v *Vault) SharedSentences(res *LookupResult, content []byte) []string {
	return marks.Shared(v.store.Addresser(), content, v.opt.MarkMinChars, res.marks, 20)
}

// ContentAddresses returns the addresses of m without its separator chunks
// (whitespace only), in order and without repeats.
func (v *Vault) ContentAddresses(ctx context.Context, m *model.Manifest) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range m.Refs {
		if seen[r.Address] {
			continue
		}
		seen[r.Address] = true
		if r.Size <= 64 {
			if b, err := v.ChunkFor(ctx, m.Node, r.Address); err == nil && chunker.Blank(b) {
				continue
			}
		}
		out = append(out, r.Address)
	}
	return out
}

// Related returns every other context that shares at least one address
// with the stored context ns/id.
func (v *Vault) Related(ctx context.Context, ns, id string, namespaces []string, withRefs bool) (*model.Manifest, *LookupResult, error) {
	m, _, err := v.Manifest(ctx, ns, id)
	if err != nil {
		return nil, nil, err
	}
	res, err := v.Find(ctx, Query{Addresses: v.ContentAddresses(ctx, m), Marks: m.Marks, Namespaces: namespaces, WithRefs: withRefs})
	if err != nil {
		return m, nil, err
	}
	kept := res.Matches[:0]
	for _, x := range res.Matches {
		if !(x.Namespace == ns && x.ID == id) {
			kept = append(kept, x)
		}
	}
	res.Matches = kept
	return m, res, nil
}

// Match is a context that shares at least one address with a lookup.
type Match struct {
	model.Head
	Matched          []string         `json:"matched"`
	MatchedSentences int              `json:"matched_sentences,omitempty"`
	Refs             []model.ChunkRef `json:"refs,omitempty"`
}

// Query is what a lookup searches for: a context matches when its address
// map holds at least one of the addresses or one of the sentence marks.
type Query struct {
	Addresses  []string
	Marks      model.Marks
	Namespaces []string // all when empty
	WithRefs   bool
}

// LookupResult lists every matching context.
type LookupResult struct {
	Queried          int     `json:"queried"`
	QueriedSentences int     `json:"queried_sentences,omitempty"`
	Scanned          int     `json:"scanned"`
	Matches          []Match `json:"matches"`
	marks            map[uint64]bool
}

// Lookup returns every context, in the given namespaces (all when none),
// whose address map contains at least one of addrs: one shared address is
// enough, and every such context is returned. Matched lists the shared
// addresses in the order they appear in the context.
func (v *Vault) Lookup(ctx context.Context, addrs []string, namespaces []string, withRefs bool) (*LookupResult, error) {
	return v.Find(ctx, Query{Addresses: addrs, Namespaces: namespaces, WithRefs: withRefs})
}

// Find returns every context that shares at least one address or one
// sentence mark with the query, sorted by namespace and id.
func (v *Vault) Find(ctx context.Context, q Query) (*LookupResult, error) {
	want := map[string]bool{}
	for _, a := range q.Addresses {
		if !address.Valid(a) {
			return nil, fmt.Errorf("address %q: not a chunk address", a)
		}
		want[a] = true
	}
	wantMarks := make(map[uint64]bool, len(q.Marks))
	for _, m := range q.Marks {
		wantMarks[m] = true
	}
	res := &LookupResult{Queried: len(want), QueriedSentences: len(wantMarks), Matches: []Match{}, marks: wantMarks}
	if len(want) == 0 && len(wantMarks) == 0 {
		return res, nil
	}
	namespaces, withRefs := q.Namespaces, q.WithRefs
	if len(namespaces) == 0 {
		nss, err := v.Namespaces(ctx)
		if err != nil {
			return nil, err
		}
		namespaces = nss
	}
	sort.Strings(namespaces)
	check := func(m *model.Manifest) {
		res.Scanned++
		var matched []string
		seen := map[string]bool{}
		for _, r := range m.Refs {
			if want[r.Address] && !seen[r.Address] {
				seen[r.Address] = true
				matched = append(matched, r.Address)
			}
		}
		sentences := 0
		if len(wantMarks) > 0 {
			for _, mk := range m.Marks {
				if wantMarks[mk] {
					sentences++
				}
			}
		}
		if len(matched) == 0 && sentences == 0 {
			return
		}
		if matched == nil {
			matched = []string{}
		}
		mt := Match{Head: m.Head, Matched: matched, MatchedSentences: sentences}
		if withRefs {
			mt.Refs = m.Refs
		}
		res.Matches = append(res.Matches, mt)
	}
	for _, ns := range namespaces {
		if err := model.ValidNamespace(ns); err != nil {
			return nil, err
		}
		if err := v.scan(ctx, ns, check); err != nil {
			return nil, err
		}
	}
	sort.Slice(res.Matches, func(i, j int) bool {
		a, b := res.Matches[i], res.Matches[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.ID < b.ID
	})
	v.m.Inc("ctxvault_lookups_total", "Overlap lookups by address.", 1)
	return res, nil
}

// scan calls fn for every context of a namespace, read from the first
// database that answers: in one streaming pass where the database supports
// it, otherwise listed page by page and read with 16 requests in flight.
func (v *Vault) scan(ctx context.Context, ns string, fn func(*model.Manifest)) error {
	if v.opt.LookupCacheTTL <= 0 {
		return v.scanFresh(ctx, ns, fn)
	}
	v.cacheMu.Lock()
	c := v.cache[ns]
	if c != nil && time.Since(c.at) < v.opt.LookupCacheTTL {
		items := make([]*model.Manifest, 0, len(c.items))
		for _, m := range c.items {
			items = append(items, m)
		}
		v.cacheMu.Unlock()
		for _, m := range items {
			fn(m)
		}
		return nil
	}
	v.cacheMu.Unlock()
	fresh := &nsCache{at: time.Now(), items: map[string]*model.Manifest{}}
	err := v.scanFresh(ctx, ns, func(m *model.Manifest) {
		fresh.items[m.ID] = m
		fn(m)
	})
	if err != nil {
		return err
	}
	v.cacheMu.Lock()
	if v.cache == nil {
		v.cache = map[string]*nsCache{}
	}
	v.cache[ns] = fresh
	v.cacheMu.Unlock()
	return nil
}

// nsCache holds the address maps of one namespace as read for a lookup.
type nsCache struct {
	at    time.Time
	items map[string]*model.Manifest
}

// cachePut and cacheDrop keep a cached namespace in step with this node's
// own writes; writes by other nodes show up when the cache expires.
func (v *Vault) cachePut(m *model.Manifest) {
	v.cacheMu.Lock()
	if c := v.cache[m.Namespace]; c != nil {
		if cur := c.items[m.ID]; cur == nil || cur.Version < m.Version {
			cp := *m
			c.items[m.ID] = &cp
		}
	}
	v.cacheMu.Unlock()
}

func (v *Vault) cacheDrop(ns, id string) {
	v.cacheMu.Lock()
	if c := v.cache[ns]; c != nil {
		delete(c.items, id)
	}
	v.cacheMu.Unlock()
}

// scanFresh reads the namespace from a mapping database.
func (v *Vault) scanFresh(ctx context.Context, ns string, fn func(*model.Manifest)) error {
	var firstErr error
	for _, b := range v.backends {
		if err := v.ensure(ctx, b, ns); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if sc, ok := b.Backend.(backend.Scanner); ok {
			err := sc.Scan(ctx, ns, func(m *model.Manifest) error { fn(m); return nil })
			if err == nil {
				return nil
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", b.Name, err)
			}
			continue
		}
		if err := v.scanByList(ctx, b, ns, fn); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", b.Name, err)
			}
			continue
		}
		return nil
	}
	return firstErr
}

func (v *Vault) scanByList(ctx context.Context, b Named, ns string, fn func(*model.Manifest)) error {
	after := ""
	for {
		heads, err := b.List(ctx, ns, after, 500)
		if err != nil {
			return err
		}
		out := make([]*model.Manifest, len(heads))
		errs := make([]error, len(heads))
		sem := make(chan struct{}, 16)
		var wg sync.WaitGroup
		for i, h := range heads {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, id string) {
				defer wg.Done()
				defer func() { <-sem }()
				out[i], errs[i] = b.Get(ctx, ns, id)
			}(i, h.ID)
		}
		wg.Wait()
		for i := range heads {
			if errors.Is(errs[i], model.ErrNotFound) {
				continue // removed meanwhile
			}
			if errs[i] != nil {
				return errs[i]
			}
			fn(out[i])
		}
		if len(heads) < 500 {
			return nil
		}
		after = heads[len(heads)-1].ID
	}
}

// writeMapping writes m to the databases under the write policy. A
// database that already holds a newer version keeps it: this write is
// superseded there, which counts as success because the newest version is
// what every reader must see.
func (v *Vault) writeMapping(ctx context.Context, m *model.Manifest) (map[string]string, error) {
	m.Version = v.nextVersion(0)
	results := make(map[string]string, len(v.backends))
	errs := make([]error, len(v.backends))
	var wg sync.WaitGroup
	for i, b := range v.backends {
		wg.Add(1)
		go func(i int, b Named) {
			defer wg.Done()
			t0 := time.Now()
			err := v.ensure(ctx, b, m.Namespace)
			if err == nil {
				err = b.Put(ctx, m)
			}
			outcome := "ok"
			switch {
			case errors.Is(err, model.ErrStale):
				outcome = "superseded"
			case err != nil:
				outcome = "error"
			}
			v.m.Inc("ctxvault_backend_ops_total", "Operations on mapping databases.", 1, "backend", b.Name, "op", "put", "outcome", outcome)
			v.m.Observe("ctxvault_backend_op_seconds", "Time of operations on mapping databases.", time.Since(t0), "backend", b.Name, "op", "put")
			errs[i] = err
		}(i, b)
	}
	wg.Wait()
	okCount := 0
	for i, b := range v.backends {
		switch {
		case errs[i] == nil:
			results[b.Name] = "ok"
			okCount++
		case errors.Is(errs[i], model.ErrStale):
			results[b.Name] = "superseded"
			okCount++
		default:
			results[b.Name] = errs[i].Error()
			v.log.Warn("mapping write failed", "backend", b.Name, "namespace", m.Namespace, "id", m.ID, "error", errs[i])
		}
	}
	met := false
	switch v.opt.WritePolicy {
	case WriteAll:
		met = okCount == len(v.backends)
	case WritePrimary:
		met = len(v.backends) > 0 && (errs[0] == nil || errors.Is(errs[0], model.ErrStale))
	case WriteAny:
		met = okCount > 0
	}
	if !met {
		return results, &BackendError{Policy: v.opt.WritePolicy, Results: results}
	}
	v.cachePut(m)
	return results, nil
}

// Manifest returns the stored manifest, from the first database in order
// that has it, and that database's name.
func (v *Vault) Manifest(ctx context.Context, ns, id string) (*model.Manifest, string, error) {
	if err := model.ValidNamespace(ns); err != nil {
		return nil, "", err
	}
	if err := model.ValidID(id); err != nil {
		return nil, "", err
	}
	var firstErr error
	for _, b := range v.backends {
		if err := v.ensure(ctx, b, ns); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", b.Name, err)
			}
			continue
		}
		m, err := b.Get(ctx, ns, id)
		outcome := "ok"
		switch {
		case err == nil:
		case errors.Is(err, model.ErrNotFound):
			outcome = "not_found"
		default:
			outcome = "error"
		}
		v.m.Inc("ctxvault_backend_ops_total", "Operations on mapping databases.", 1, "backend", b.Name, "op", "get", "outcome", outcome)
		if err == nil {
			return m, b.Name, nil
		}
		if !errors.Is(err, model.ErrNotFound) && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", b.Name, err)
			v.log.Warn("mapping read failed", "backend", b.Name, "namespace", ns, "id", id, "error", err)
		}
	}
	if firstErr != nil {
		return nil, "", firstErr
	}
	return nil, "", model.ErrNotFound
}

// Prepare makes every chunk of m available locally, fetching missing ones
// from the node that wrote the context. Call it before streaming, so that a
// missing chunk is reported before any byte is sent.
func (v *Vault) Prepare(ctx context.Context, m *model.Manifest) error {
	for _, r := range m.Refs {
		if v.store.Has(r.Address) {
			continue
		}
		if _, err := v.fetch(ctx, m.Node, r.Address); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrUnreadable, r.Address, err)
		}
	}
	return nil
}

// WriteTo writes the bytes of m to w in order; offset and length select a
// range (length < 0 means to the end).
func (v *Vault) WriteTo(ctx context.Context, m *model.Manifest, w io.Writer, offset, length int64) error {
	end := m.Bytes
	if length >= 0 && offset+length < end {
		end = offset + length
	}
	for _, r := range m.Refs {
		if r.Offset+r.Size <= offset || r.Offset >= end {
			continue
		}
		data, err := v.chunk(ctx, m.Node, r.Address)
		if err != nil {
			return err
		}
		lo := max(offset-r.Offset, 0)
		hi := min(end-r.Offset, r.Size)
		if _, err := w.Write(data[lo:hi]); err != nil {
			return err
		}
	}
	return nil
}

func (v *Vault) chunk(ctx context.Context, node, addr string) ([]byte, error) {
	data, err := v.store.Get(addr)
	if err == nil {
		return data, nil
	}
	if !errors.Is(err, chunkstore.ErrNotFound) {
		return nil, err
	}
	return v.fetch(ctx, node, addr)
}

// ChunkFor returns a chunk of a context written by node: from the local
// store, or fetched (and verified) from that node.
func (v *Vault) ChunkFor(ctx context.Context, node, addr string) ([]byte, error) {
	return v.chunk(ctx, node, addr)
}

// Namespaces lists the namespaces known to any mapping database.
func (v *Vault) Namespaces(ctx context.Context) ([]string, error) {
	seen := map[string]bool{}
	var firstErr error
	ok := false
	for _, b := range v.backends {
		nss, err := b.Namespaces(ctx)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", b.Name, err)
			}
			continue
		}
		ok = true
		for _, n := range nss {
			seen[n] = true
		}
	}
	if !ok && firstErr != nil {
		return nil, firstErr
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// rehome reads every chunk of m (from the local store, or the node that
// wrote it), makes sure each is stored here under an address of this node's
// current addressing, and returns the chunk list with those addresses, the
// addresses that were replaced, and the content.
func (v *Vault) rehome(ctx context.Context, m *model.Manifest) (refs []model.ChunkRef, replaced []string, content []byte, err error) {
	a := v.store.Addresser()
	refs = make([]model.ChunkRef, len(m.Refs))
	content = make([]byte, 0, m.Bytes)
	var off int64
	for i, r := range m.Refs {
		if r.Offset != off {
			return nil, nil, nil, fmt.Errorf("context %s/%s: chunk %d is out of place", m.Namespace, m.ID, i)
		}
		data, err := v.chunk(ctx, m.Node, r.Address)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("context %s/%s: chunk %d (%s): %w", m.Namespace, m.ID, i, r.Address, err)
		}
		if int64(len(data)) != r.Size {
			return nil, nil, nil, fmt.Errorf("context %s/%s: chunk %d has %d bytes, the map says %d", m.Namespace, m.ID, i, len(data), r.Size)
		}
		addr := r.Address
		if a.Foreign(addr) {
			addr = a.Of(data)
		}
		if addr != r.Address {
			if _, _, err := v.store.Put(data); err != nil {
				return nil, nil, nil, err
			}
			replaced = append(replaced, r.Address)
		} else if !v.store.Has(addr) {
			if _, err := v.store.PutAddr(addr, data); err != nil {
				return nil, nil, nil, err
			}
		}
		refs[i] = model.ChunkRef{Address: addr, Offset: off, Size: r.Size}
		content = append(content, data...)
		off += r.Size
	}
	if off != m.Bytes {
		return nil, nil, nil, fmt.Errorf("context %s/%s: the chunks cover %d bytes, the head says %d", m.Namespace, m.ID, off, m.Bytes)
	}
	return refs, replaced, content, nil
}

func rootOf(refs []model.ChunkRef) string {
	addrs := make([]string, len(refs))
	sizes := make([]int64, len(refs))
	for i, r := range refs {
		addrs[i], sizes[i] = r.Address, r.Size
	}
	return address.Root(addrs, sizes)
}

// Adopt stores a manifest brought from elsewhere as a context of this node.
// Its chunks must be readable here (in the local store, or from the node it
// names). Chunks whose addresses were made with another key, or without one,
// are stored again under this node's addressing, and the sentence marks are
// computed again, so an adopted context is like one stored here. The version
// moves above the one it had. The addresses that were replaced are returned.
func (v *Vault) Adopt(ctx context.Context, m *model.Manifest) (map[string]string, []string, error) {
	if err := model.ValidNamespace(m.Namespace); err != nil {
		return nil, nil, err
	}
	if err := model.ValidID(m.ID); err != nil {
		return nil, nil, err
	}
	if rootOf(m.Refs) != m.Root {
		return nil, nil, fmt.Errorf("context %s/%s: the chunk list does not match its root address", m.Namespace, m.ID)
	}
	refs, replaced, content, err := v.rehome(ctx, m)
	if err != nil {
		return nil, nil, err
	}
	c := *m
	c.Refs = refs
	c.Root = rootOf(refs)
	c.Marks, _ = v.marksOf(content)
	c.Node = v.opt.Node.ID
	c.Chunks = len(c.Refs)
	c.UpdatedMs = time.Now().UnixMilli()
	v.verMu.Lock()
	if v.lastVer < m.Version {
		v.lastVer = m.Version
	}
	v.verMu.Unlock()
	results, err := v.writeMapping(ctx, &c)
	return results, replaced, err
}

// ReaddressReport summarizes a Readdress run.
type ReaddressReport struct {
	DryRun   bool              `json:"dry_run"`
	Keyed    bool              `json:"keyed"`
	Scanned  int               `json:"scanned"`
	Contexts int               `json:"contexts_changed"`
	Chunks   int               `json:"chunks_readdressed"`
	Failed   map[string]string `json:"failed,omitempty"`
}

// Readdress rewrites every context whose chunk addresses were not made with
// this node's current addressing: plain addresses after an address key was
// set, or addresses under an earlier key (storage.previous_address_keys).
// Each such chunk is stored again under its new address and the context's
// map is written with a new version; the old chunk files are removed by the
// next garbage collection. A dry run counts the contexts that may need it.
func (v *Vault) Readdress(ctx context.Context, namespaces []string, dryRun bool) (*ReaddressReport, error) {
	a := v.store.Addresser()
	rep := &ReaddressReport{DryRun: dryRun, Keyed: a.Keyed(), Failed: map[string]string{}}
	if len(namespaces) == 0 {
		nss, err := v.Namespaces(ctx)
		if err != nil {
			return nil, err
		}
		namespaces = nss
	}
	for _, ns := range namespaces {
		var todo []*model.Manifest
		err := v.scanFresh(ctx, ns, func(m *model.Manifest) {
			rep.Scanned++
			for _, r := range m.Refs {
				if a.Foreign(r.Address) {
					todo = append(todo, m)
					return
				}
			}
		})
		if err != nil {
			return rep, err
		}
		for _, m := range todo {
			if dryRun {
				rep.Contexts++
				continue
			}
			_, replaced, err := v.Adopt(ctx, m)
			if err != nil {
				rep.Failed[m.Namespace+"/"+m.ID] = err.Error()
				continue
			}
			if len(replaced) > 0 {
				rep.Contexts++
				rep.Chunks += len(replaced)
			}
		}
	}
	if len(rep.Failed) == 0 {
		rep.Failed = nil
	}
	return rep, nil
}

// Content returns the bytes of a stored context, put back together from its
// chunks (fetched from the writing node when needed) and verified.
func (v *Vault) Content(ctx context.Context, ns, id string) ([]byte, error) {
	m, _, err := v.Manifest(ctx, ns, id)
	if err != nil {
		return nil, err
	}
	if err := v.Prepare(ctx, m); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Grow(int(m.Bytes))
	if err := v.WriteTo(ctx, m, &buf, 0, -1); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Chunk returns a chunk held by this node.
func (v *Vault) Chunk(addr string) ([]byte, error) { return v.store.Get(addr) }

// PutChunk stores one chunk and returns its address.
func (v *Vault) PutChunk(data []byte) (string, bool, error) { return v.store.Put(data) }

func (v *Vault) nodeURL(ctx context.Context, node string, refresh bool) string {
	v.nodesMu.Lock()
	u, ok := v.nodes[node]
	stale := time.Since(v.nodesAt) > time.Minute
	v.nodesMu.Unlock()
	if ok && !refresh && !stale {
		return u
	}
	found := map[string]string{}
	for _, b := range v.backends {
		ns, err := b.Nodes(ctx)
		if err != nil {
			continue
		}
		for _, n := range ns {
			if n.URL != "" {
				found[n.ID] = n.URL
			}
		}
	}
	v.nodesMu.Lock()
	for k, val := range found {
		v.nodes[k] = val
	}
	v.nodesAt = time.Now()
	u = v.nodes[node]
	v.nodesMu.Unlock()
	return u
}

// fetch reads a chunk from the node that wrote it, checks it against its
// address and, with replicate_on_read, keeps a local copy.
func (v *Vault) fetch(ctx context.Context, node, addr string) ([]byte, error) {
	if node == v.opt.Node.ID || node == "" {
		return nil, fmt.Errorf("chunk %s is missing from this node's store (%s), which wrote it", addr, v.store.Dir())
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		u := v.nodeURL(ctx, node, attempt > 0)
		if u == "" {
			lastErr = fmt.Errorf("node %q is not registered in any mapping database", node)
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(u, "/")+"/v1/chunks/"+addr, nil)
		if err != nil {
			return nil, err
		}
		if v.opt.PeerToken != "" {
			req.Header.Set("Authorization", "Bearer "+v.opt.PeerToken)
		}
		resp, err := v.http.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, chunker.MaxChunk+1))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("node %q answered %s", node, resp.Status)
			continue
		}
		if !v.store.Addresser().Verify(addr, data) {
			v.m.Inc("ctxvault_peer_fetch_total", "Chunks fetched from other nodes.", 1, "outcome", "mismatch")
			return nil, fmt.Errorf("node %q sent bytes that do not match %s (with keyed addresses, every node needs the same storage.address_key)", node, addr)
		}
		v.m.Inc("ctxvault_peer_fetch_total", "Chunks fetched from other nodes.", 1, "outcome", "ok")
		if v.opt.ReplicateOnRead {
			if _, err := v.store.PutAddr(addr, data); err != nil {
				v.log.Warn("could not keep a fetched chunk", "address", addr, "error", err)
			}
		}
		return data, nil
	}
	v.m.Inc("ctxvault_peer_fetch_total", "Chunks fetched from other nodes.", 1, "outcome", "error")
	return nil, lastErr
}

// Delete removes a context from every database. Its chunks stay until a
// garbage collection finds them unreferenced.
func (v *Vault) Delete(ctx context.Context, ns, id string) (bool, map[string]string, error) {
	if err := model.ValidNamespace(ns); err != nil {
		return false, nil, err
	}
	if err := model.ValidID(id); err != nil {
		return false, nil, err
	}
	v.cacheDrop(ns, id)
	results := map[string]string{}
	found := false
	var failed bool
	for _, b := range v.backends {
		err := v.ensure(ctx, b, ns)
		var ok bool
		if err == nil {
			ok, err = b.Delete(ctx, ns, id)
		}
		switch {
		case err != nil:
			results[b.Name] = err.Error()
			failed = true
		case ok:
			results[b.Name] = "deleted"
			found = true
		default:
			results[b.Name] = "not_found"
		}
	}
	if failed && v.opt.WritePolicy == WriteAll {
		return found, results, &BackendError{Policy: v.opt.WritePolicy, Results: results}
	}
	return found, results, nil
}

// List returns context heads of a namespace from the first database that answers.
func (v *Vault) List(ctx context.Context, ns, after string, limit int) ([]model.Head, string, error) {
	if err := model.ValidNamespace(ns); err != nil {
		return nil, "", err
	}
	var firstErr error
	for _, b := range v.backends {
		if err := v.ensure(ctx, b, ns); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		heads, err := b.List(ctx, ns, after, limit)
		if err == nil {
			return heads, b.Name, nil
		}
		if firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", b.Name, err)
		}
	}
	return nil, "", firstErr
}

// GCReport summarizes a garbage collection.
type GCReport struct {
	DryRun     bool   `json:"dry_run"`
	Referenced int    `json:"referenced"`
	Scanned    int    `json:"scanned"`
	Removed    int    `json:"removed"`
	Kept       int    `json:"kept_recent"`
	FreedBytes int64  `json:"freed_bytes"`
	Took       string `json:"took"`
}

// GC removes local chunks that no context in any database references and
// that are older than the grace period. It stops without removing anything
// if any database cannot list its references.
func (v *Vault) GC(ctx context.Context, dryRun bool) (*GCReport, error) {
	start := time.Now()
	refs := map[string]struct{}{}
	for _, b := range v.backends {
		err := b.Refs(ctx, func(a string) error {
			refs[a] = struct{}{}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("garbage collection stopped, nothing removed: %s cannot list references: %w", b.Name, err)
		}
	}
	rep := &GCReport{DryRun: dryRun, Referenced: len(refs)}
	cutoff := time.Now().Add(-v.opt.GCGrace)
	type victim struct {
		addr string
		size int64
	}
	var victims []victim
	err := v.store.Walk(func(addr string, size int64, mod time.Time) error {
		rep.Scanned++
		if _, ok := refs[addr]; ok {
			return nil
		}
		if mod.After(cutoff) {
			rep.Kept++
			return nil
		}
		victims = append(victims, victim{addr, size})
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, vc := range victims {
		if !dryRun {
			if err := v.store.Delete(vc.addr); err != nil {
				return rep, err
			}
		}
		rep.Removed++
		rep.FreedBytes += vc.size
	}
	rep.Took = time.Since(start).Round(time.Millisecond).String()
	if !dryRun {
		v.m.Inc("ctxvault_gc_removed_total", "Chunks removed by garbage collection.", uint64(rep.Removed))
	}
	return rep, nil
}

// BackendStatus is the health and layout of one database.
type BackendStatus struct {
	Name   string            `json:"name"`
	Kind   string            `json:"kind"`
	OK     bool              `json:"ok"`
	Error  string            `json:"error,omitempty"`
	Layout map[string]string `json:"layout"`
}

// Status pings every database.
func (v *Vault) Status(ctx context.Context) []BackendStatus {
	out := make([]BackendStatus, len(v.backends))
	var wg sync.WaitGroup
	for i, b := range v.backends {
		wg.Add(1)
		go func(i int, b Named) {
			defer wg.Done()
			st := BackendStatus{Name: b.Name, Kind: b.Kind, Layout: b.Layout(), OK: true}
			if err := b.Ping(ctx); err != nil {
				st.OK, st.Error = false, err.Error()
			}
			out[i] = st
		}(i, b)
	}
	wg.Wait()
	return out
}

// Register records this node in every database (best effort).
func (v *Vault) Register(ctx context.Context) {
	n := v.opt.Node
	n.UpdatedMs = time.Now().UnixMilli()
	for _, b := range v.backends {
		if err := b.RegisterNode(ctx, n); err != nil {
			v.log.Warn("could not register this node", "backend", b.Name, "error", err)
		}
	}
}
