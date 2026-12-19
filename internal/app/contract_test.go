package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/chunker"
	"github.com/snclabs/ctxvault/internal/chunkstore"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/vault"
)

// Databases the contract runs against. SQLite always runs; the others run
// when CTXVAULT_TEST_<KIND>_DSN is set (scripts/test-databases.sh starts
// local servers where it can).
var contractKinds = []string{"sqlite", "postgres", "mysql", "oracle", "sqlserver", "redis", "mongodb", "cassandra", "dynamodb", "elasticsearch"}

func dsnFor(t *testing.T, kind string) string {
	if kind == "sqlite" {
		return filepath.Join(t.TempDir(), "mapping.db")
	}
	if dsn := os.Getenv("CTXVAULT_TEST_" + strings.ToUpper(kind) + "_DSN"); dsn != "" {
		return dsn
	}
	// The two HTTP-based kinds fall back to an in-process emulation of
	// their API (fakes_test.go) when no real server is given.
	switch kind {
	case "dynamodb":
		t.Log("EMULATED: no CTXVAULT_TEST_DYNAMODB_DSN, using the in-process emulation")
		return startFakeDynamo(t)
	case "elasticsearch":
		t.Log("EMULATED: no CTXVAULT_TEST_ELASTICSEARCH_DSN, using the in-process emulation")
		return startFakeSearch(t)
	}
	return ""
}

func randPrefix() string {
	var b [4]byte
	rand.Read(b[:])
	return "t" + hex.EncodeToString(b[:])
}

func openBackend(t *testing.T, c backend.Config) backend.Backend {
	t.Helper()
	b, err := backend.New(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := b.Open(ctx); err != nil {
		b.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

func manifest(ns, id string, ver int64, n int, salt string) *model.Manifest {
	m := &model.Manifest{Head: model.Head{Namespace: ns, ID: id, Version: ver, Strategy: "text", Node: "node-a", CreatedMs: 1, UpdatedMs: ver / 1000}}
	var addrs []string
	var sizes []int64
	off := int64(0)
	for i := 0; i < n; i++ {
		a := address.Of([]byte(fmt.Sprintf("%s-%d", salt, i)))
		size := int64(100 + i)
		m.Refs = append(m.Refs, model.ChunkRef{Address: a, Offset: off, Size: size})
		addrs, sizes = append(addrs, a), append(sizes, size)
		off += size
	}
	m.Bytes, m.Chunks, m.Root = off, n, address.Root(addrs, sizes)
	return m
}

func TestBackendContract(t *testing.T) {
	for _, kind := range contractKinds {
		for _, perNS := range []bool{false, true} {
			name := kind
			if perNS {
				name += "/per_namespace"
			}
			t.Run(name, func(t *testing.T) {
				dsn := dsnFor(t, kind)
				if dsn == "" {
					t.Skipf("NOT RUN: set CTXVAULT_TEST_%s_DSN to run against a real server", strings.ToUpper(kind))
				}
				cfg := backend.Config{Name: "t", Kind: kind, DSN: dsn, Prefix: randPrefix(), PerNamespace: perNS, AutoCreate: true, Timeout: 30 * time.Second}
				if kind == "cassandra" {
					cfg.Schema = "ctxvault_test"
				}
				runContract(t, cfg)
			})
		}
	}
}

func runContract(t *testing.T, cfg backend.Config) {
	ctx := context.Background()
	b := openBackend(t, cfg)
	// Opening again finds what the first open created.
	openBackend(t, cfg)

	ns, ns2 := "alpha", "beta_two"
	for _, n := range []string{ns, ns2} {
		if err := b.Ensure(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Get(ctx, ns, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}

	// More chunk rows than one insert statement carries, empty content type
	// (Oracle stores it as NULL) and labels.
	v1 := manifest(ns, "doc-1", 1_700_000_000_000_001, 1201, "v1")
	v1.Labels = map[string]string{"source": "unit-test", "lang": "ko"}
	if err := b.Put(ctx, v1); err != nil {
		t.Fatal(err)
	}
	got, err := b.Get(ctx, ns, "doc-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != v1.Version || got.Root != v1.Root || len(got.Refs) != 1201 || got.Refs[1200] != v1.Refs[1200] || got.Labels["lang"] != "ko" || got.ContentType != "" {
		t.Fatalf("round trip: version %d root %s refs %d labels %v ctype %q", got.Version, got.Root, len(got.Refs), got.Labels, got.ContentType)
	}

	// A newer version replaces the chunk list; an older one is not applied.
	v2 := manifest(ns, "doc-1", v1.Version+5, 3, "v2")
	v2.ContentType = "text/markdown"
	if err := b.Put(ctx, v2); err != nil {
		t.Fatal(err)
	}
	old := manifest(ns, "doc-1", v1.Version+1, 2, "old")
	if err := b.Put(ctx, old); err != nil && !errors.Is(err, model.ErrStale) {
		t.Fatal(err)
	} else if err == nil && cfg.Kind != "cassandra" {
		t.Fatal("an older version was accepted without ErrStale")
	}
	got, err = b.Get(ctx, ns, "doc-1")
	if err != nil || got.Version != v2.Version || len(got.Refs) != 3 || got.Refs[0] != v2.Refs[0] || got.ContentType != "text/markdown" {
		t.Fatalf("after replace: %+v %v", got, err)
	}
	if got.CreatedMs != v1.CreatedMs {
		t.Fatalf("creation time changed on replace: %d -> %d", v1.CreatedMs, got.CreatedMs)
	}

	// Listing in id order, with paging, per namespace.
	for i, id := range []string{"c", "a", "b"} {
		if err := b.Put(ctx, manifest(ns, id, v1.Version+int64(i), 1, id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Put(ctx, manifest(ns2, "other", v1.Version, 2, "other")); err != nil {
		t.Fatal(err)
	}
	heads, err := b.List(ctx, ns, "", 3)
	if err != nil {
		t.Fatal(err)
	}
	if ids(heads) != "a,b,c" {
		t.Fatalf("list page 1: %s", ids(heads))
	}
	heads, err = b.List(ctx, ns, "c", 10)
	if err != nil || ids(heads) != "doc-1" {
		t.Fatalf("list page 2: %s %v", ids(heads), err)
	}
	if heads[0].Chunks != 3 || heads[0].Root != v2.Root {
		t.Fatalf("listed head: %+v", heads[0])
	}
	if heads, _ := b.List(ctx, ns2, "", 10); ids(heads) != "other" {
		t.Fatalf("namespaces are not separate: %s", ids(heads))
	}

	// Both namespaces are listed (an export relies on it).
	if nss, err := b.Namespaces(ctx); err != nil || !strings.Contains(","+strings.Join(nss, ",")+",", ","+ns+",") || !strings.Contains(","+strings.Join(nss, ",")+",", ","+ns2+",") {
		t.Fatalf("namespaces: %v %v", nss, err)
	}

	// Every referenced address is reported, across namespaces.
	refs := map[string]bool{}
	if err := b.Refs(ctx, func(a string) error { refs[a] = true; return nil }); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*model.Manifest{v2, manifest(ns2, "other", 0, 2, "other")} {
		for _, r := range m.Refs {
			if !refs[r.Address] {
				t.Fatalf("Refs misses %s of %s/%s", r.Address, m.Namespace, m.ID)
			}
		}
	}

	// Deleting.
	if ok, err := b.Delete(ctx, ns, "doc-1"); err != nil || !ok {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if ok, err := b.Delete(ctx, ns, "doc-1"); err != nil || ok {
		t.Fatalf("second delete: %v %v", ok, err)
	}
	if _, err := b.Get(ctx, ns, "doc-1"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if heads, _ := b.List(ctx, ns, "", 10); ids(heads) != "a,b,c" {
		t.Fatalf("list after delete: %s", ids(heads))
	}

	// The largest context the default limits allow, in one record: 50,000
	// chunks and 20,000 sentence marks. Then a small version replaces it.
	big := manifest(ns2, "big", v1.Version, 50000, "big")
	for i := 0; i < 20000; i++ {
		big.Marks = append(big.Marks, uint64(i)*0x9E3779B97F4A7C15)
	}
	if err := b.Put(ctx, big); err != nil {
		t.Fatalf("50,000-chunk context: %v", err)
	}
	gotBig, err := b.Get(ctx, ns2, "big")
	if err != nil || len(gotBig.Refs) != 50000 || gotBig.Refs[49999] != big.Refs[49999] || len(gotBig.Marks) != 20000 || gotBig.Marks[19999] != big.Marks[19999] {
		t.Fatalf("50,000-chunk context read back: %v", err)
	}
	small := manifest(ns2, "big", v1.Version+9, 2, "small")
	if err := b.Put(ctx, small); err != nil {
		t.Fatal(err)
	}
	if got, err := b.Get(ctx, ns2, "big"); err != nil || len(got.Refs) != 2 || len(got.Marks) != 0 {
		t.Fatalf("small version after the large one: %v", err)
	}
	if ok, err := b.Delete(ctx, ns2, "big"); err != nil || !ok {
		t.Fatalf("delete the large context: %v %v", ok, err)
	}

	// Node registry.
	if err := b.RegisterNode(ctx, model.Node{ID: "node-a", URL: "http://a:8080", UpdatedMs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := b.RegisterNode(ctx, model.Node{ID: "node-a", URL: "https://a:8443", UpdatedMs: 2}); err != nil {
		t.Fatal(err)
	}
	nodes, err := b.Nodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range nodes {
		if n.ID == "node-a" {
			found = n.URL == "https://a:8443"
		}
	}
	if !found {
		t.Fatalf("node registry: %+v", nodes)
	}
	if err := b.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if l := b.Layout(); l["contexts"] == "" || l["chunks"] != "" {
		t.Fatalf("layout: %v", l)
	}
}

func ids(hs []model.Head) string {
	var s []string
	for _, h := range hs {
		s = append(s, h.ID)
	}
	return strings.Join(s, ",")
}

// A missing table is not created without auto_create; a custom template
// names the objects.
func TestAutoCreateOffAndTemplates(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "m.db")
	b, err := backend.New(backend.Config{Name: "t", Kind: "sqlite", DSN: dsn, Prefix: "cv", AutoCreate: false})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Open(context.Background()); err == nil || !strings.Contains(err.Error(), "auto_create is off") {
		t.Fatalf("missing tables without auto_create: %v", err)
	}
	b2 := openBackend(t, backend.Config{Name: "t", Kind: "sqlite", DSN: dsn, Prefix: "cv", Template: "app_{prefix}_{object}_v1", AutoCreate: true})
	l := b2.Layout()
	keys := []string{}
	for k := range l {
		keys = append(keys, k+"="+l[k])
	}
	sort.Strings(keys)
	if l["contexts"] != "app_cv_contexts_v1" || l["meta"] != "app_cv_meta_v1" {
		t.Fatalf("template: %v", keys)
	}
}

// Many writers replace the same context at once through the service. Every
// write succeeds (a lost race is retried with a newer version), and what is
// stored afterwards is one complete version whose root matches its chunks.
func TestConcurrentWritersSameContext(t *testing.T) {
	for _, kind := range contractKinds {
		t.Run(kind, func(t *testing.T) {
			dsn := dsnFor(t, kind)
			if dsn == "" {
				t.Skipf("NOT RUN: set CTXVAULT_TEST_%s_DSN", strings.ToUpper(kind))
			}
			b := openBackend(t, backend.Config{Name: "main", Kind: kind, DSN: dsn, Prefix: randPrefix(), AutoCreate: true, Timeout: 30 * time.Second, Schema: map[bool]string{true: "ctxvault_test"}[kind == "cassandra"]})
			store, err := chunkstore.Open(t.TempDir(), chunkstore.Options{})
			if err != nil {
				t.Fatal(err)
			}
			v := vault.New(store, []vault.Named{{Name: "main", Kind: kind, Backend: b}}, vault.Options{
				Node: model.Node{ID: "n1"}, Chunking: chunker.Options{Strategy: "auto"}, MaxChunks: 10000, WritePolicy: vault.WriteAll,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			var wg sync.WaitGroup
			errs := make(chan error, 64)
			for w := 0; w < 16; w++ {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					for i := 0; i < 5; i++ {
						data := []byte(strings.Repeat(fmt.Sprintf("writer %d round %d. ", w, i), 300+w*10))
						if _, err := v.Put(context.Background(), vault.PutRequest{Namespace: "race", ID: "same", Data: data}); err != nil {
							errs <- err
							return
						}
					}
				}(w)
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatal(err)
			}
			m, _, err := v.Manifest(context.Background(), "race", "same")
			if err != nil {
				t.Fatal(err)
			}
			var addrs []string
			var sizes []int64
			off := int64(0)
			for _, r := range m.Refs {
				if r.Offset != off {
					t.Fatalf("chunk offsets are not contiguous at %d", off)
				}
				addrs, sizes = append(addrs, r.Address), append(sizes, r.Size)
				off += r.Size
			}
			if off != m.Bytes || len(m.Refs) != m.Chunks || address.Root(addrs, sizes) != m.Root {
				t.Fatalf("stored manifest mixes versions: bytes %d/%d chunks %d/%d", off, m.Bytes, len(m.Refs), m.Chunks)
			}
			var buf bytes.Buffer
			if err := v.WriteTo(context.Background(), m, &buf, 0, -1); err != nil || !strings.HasPrefix(buf.String(), "writer ") {
				t.Fatalf("reading the winner back: %v", err)
			}
		})
	}
}

// A context is one record in the mapping database: one row, whatever the
// number of chunks, and no table of chunk rows.
func TestOneRecordPerContext(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "m.db")
	b := openBackend(t, backend.Config{Name: "t", Kind: "sqlite", DSN: dsn, Prefix: "cv", AutoCreate: true})
	ctx := context.Background()
	for i, n := range []int{1, 1201, 10000} {
		if err := b.Put(ctx, manifest("ns", fmt.Sprintf("doc-%d", i), 10+int64(i), n, fmt.Sprint(n))); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows int
	db.QueryRow(`SELECT COUNT(*) FROM "cv_contexts"`).Scan(&rows)
	if rows != 3 {
		t.Fatalf("%d rows for 3 contexts", rows)
	}
	var tables []string
	r, _ := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	for r.Next() {
		var n string
		r.Scan(&n)
		tables = append(tables, n)
	}
	r.Close()
	if strings.Join(tables, ",") != "cv_contexts,cv_meta,cv_nodes" {
		t.Fatalf("tables: %v", tables)
	}
	var cmap string
	db.QueryRow(`SELECT "chunk_map" FROM "cv_contexts" WHERE "ctx_id" = 'doc-2'`).Scan(&cmap)
	if !strings.HasPrefix(cmap, "cvm1:") || len(cmap) > 500_000 {
		t.Fatalf("chunk map of 10,000 chunks: %d bytes, prefix %q", len(cmap), cmap[:min(5, len(cmap))])
	}
	if m, err := b.Get(ctx, "ns", "doc-2"); err != nil || len(m.Refs) != 10000 {
		t.Fatalf("read back: %v", err)
	}
}

// A database written by an earlier schema is refused, not mixed with the new layout.
func TestOlderSchemaRefused(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "m.db")
	openBackend(t, backend.Config{Name: "t", Kind: "sqlite", DSN: dsn, Prefix: "cv", AutoCreate: true})
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec(`UPDATE "cv_meta" SET "v" = '1' WHERE "k" = 'schema_version'`)
	db.Close()
	b, _ := backend.New(backend.Config{Name: "t", Kind: "sqlite", DSN: dsn, Prefix: "cv", AutoCreate: true})
	defer b.Close()
	if err := b.Open(context.Background()); !errors.Is(err, backend.ErrOlderSchema) || !strings.Contains(err.Error(), "export with the earlier release") {
		t.Fatalf("schema 1: %v", err)
	}
}
