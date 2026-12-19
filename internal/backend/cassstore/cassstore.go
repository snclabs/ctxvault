//go:build !no_cassandra

// Package cassstore stores context mappings in Apache Cassandra and
// ScyllaDB.
//
// Tables (names from the configured template, in the keyspace named by
// schema, the DSN path, or "ctxvault"):
//
//	<contexts>  PRIMARY KEY ((ns, id)): one row per context, head fields and
//	            "map", the whole address list as one value (package chunkmap)
//	<index>     PRIMARY KEY ((ns), id): head fields, for listing in id order
//	<meta>      k -> v (schema_version, owner, ns:<name>)
//	<nodes>     node_id -> url, updated_ms
//
// Every write uses the context version (microseconds) as its write
// timestamp, so the database itself keeps the newest version: an older
// version that arrives late is shadowed instead of overwriting a newer one.
package cassstore

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gocql/gocql"

	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/chunkmap"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/naming"
	"github.com/snclabs/ctxvault/internal/version"
)

func init() {
	backend.Register(&backend.Kind{
		Name: "cassandra", Aliases: []string{"scylladb", "scylla"},
		Module: "github.com/gocql/gocql",
		New:    newStore,
	})
}

type store struct {
	cfg      backend.Config
	cluster  *gocql.ClusterConfig
	keyspace string
	sess     *gocql.Session
	shared   naming.Layout
	mu       sync.Mutex
	ready    map[string]naming.Layout
}

// newStore reads cassandra://user:pass@host1,host2:9042/keyspace?consistency=local_quorum&local_dc=dc1
func newStore(c backend.Config) (backend.Backend, error) {
	u, err := url.Parse(c.DSN)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("backend %q: dsn must look like cassandra://user:pass@host1,host2:9042/keyspace", c.Name)
	}
	port := 9042
	var hosts []string
	for _, h := range strings.Split(u.Host, ",") {
		host := h
		if i := strings.LastIndexByte(h, ':'); i > 0 && !strings.HasSuffix(h, "]") {
			p, err := strconv.Atoi(h[i+1:])
			if err != nil {
				return nil, fmt.Errorf("backend %q: port in %q", c.Name, h)
			}
			port, host = p, h[:i]
		}
		hosts = append(hosts, host)
	}
	cl := gocql.NewCluster(hosts...)
	cl.Port = port
	if u.User != nil {
		pw, _ := u.User.Password()
		cl.Authenticator = gocql.PasswordAuthenticator{Username: u.User.Username(), Password: pw}
	}
	q := u.Query()
	cl.Consistency = gocql.LocalQuorum
	if v := q.Get("consistency"); v != "" {
		cons, err := gocql.ParseConsistencyWrapper(v)
		if err != nil {
			return nil, fmt.Errorf("backend %q: consistency %q: %v", c.Name, v, err)
		}
		cl.Consistency = cons
	}
	if dc := q.Get("local_dc"); dc != "" {
		cl.PoolConfig.HostSelectionPolicy = gocql.TokenAwareHostPolicy(gocql.DCAwareRoundRobinPolicy(dc))
	}
	if c.Timeout > 0 {
		cl.Timeout, cl.ConnectTimeout = c.Timeout, c.Timeout
	}
	if t, err := c.TLS.Config(); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	} else if t != nil {
		cl.SslOpts = &gocql.SslOptions{Config: t, EnableHostVerification: !t.InsecureSkipVerify}
	}
	if c.MaxOpen > 0 {
		cl.NumConns = c.MaxOpen
	}
	ks := c.Schema
	if ks == "" {
		ks = strings.Trim(u.Path, "/")
	}
	if ks == "" {
		ks = "ctxvault"
	}
	ks = naming.Clean(naming.Rules["cassandra"], ks)
	s := &store{cfg: c, cluster: cl, keyspace: ks, ready: map[string]naming.Layout{}}
	if s.shared, err = naming.For("cassandra", c.Template, c.Prefix, "", false); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	}
	return s, nil
}

func (s *store) t(name string) string { return s.keyspace + "." + name }

func (s *store) Layout() map[string]string {
	l := s.shared
	if s.cfg.PerNamespace {
		l, _ = naming.For("cassandra", s.cfg.Template, s.cfg.Prefix, "<namespace>", true)
	}
	return map[string]string{"keyspace": s.keyspace, "contexts": l.Contexts, "index": l.Index, "meta": s.shared.Meta, "nodes": s.shared.Nodes}
}

func (s *store) Ping(ctx context.Context) error {
	if s.sess == nil {
		return errors.New("not connected")
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.sess.Query("SELECT release_version FROM system.local").WithContext(ctx).Exec()
}

func (s *store) Close() error {
	if s.sess != nil {
		s.sess.Close()
	}
	return nil
}

func (s *store) replication() string {
	if dcs := s.cfg.Options["datacenters"]; dcs != "" { // "dc1:3,dc2:3"
		parts := []string{"'class': 'NetworkTopologyStrategy'"}
		for _, d := range strings.Split(dcs, ",") {
			kv := strings.SplitN(strings.TrimSpace(d), ":", 2)
			if len(kv) == 2 {
				parts = append(parts, "'"+strings.ReplaceAll(kv[0], "'", "")+"': "+strconv.Itoa(atoi(kv[1], 3)))
			}
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return "{'class': 'SimpleStrategy', 'replication_factor': " + strconv.Itoa(atoi(s.cfg.Options["replication_factor"], 1)) + "}"
}

func atoi(s string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n > 0 {
		return n
	}
	return def
}

func (s *store) Open(ctx context.Context) error {
	sess, err := s.cluster.CreateSession()
	if err != nil {
		return fmt.Errorf("backend %q: cannot connect to %s: %w", s.cfg.Name, backend.RedactDSN(s.cfg.DSN), err)
	}
	s.sess = sess
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	if s.cfg.AutoCreate {
		if err := sess.Query("CREATE KEYSPACE IF NOT EXISTS " + s.keyspace + " WITH replication = " + s.replication()).WithContext(ctx).Exec(); err != nil {
			return fmt.Errorf("backend %q: creating keyspace %s: %w", s.cfg.Name, s.keyspace, err)
		}
	}
	if err := s.table(ctx, s.shared.Meta, "k text PRIMARY KEY, v text", "k, v"); err != nil {
		return err
	}
	if err := s.table(ctx, s.shared.Nodes, "node_id text PRIMARY KEY, url text, updated_ms bigint", "node_id, url, updated_ms"); err != nil {
		return err
	}
	var owner, ver string
	_ = sess.Query("SELECT v FROM " + s.t(s.shared.Meta) + " WHERE k = 'owner'").WithContext(ctx).Scan(&owner)
	if owner == "" {
		var any string
		if err := sess.Query("SELECT k FROM " + s.t(s.shared.Meta) + " LIMIT 1").WithContext(ctx).Scan(&any); err == nil {
			return fmt.Errorf("backend %q: table %s %w; set another prefix or template", s.cfg.Name, s.shared.Meta, backend.ErrForeignObject)
		}
		for k, v := range map[string]string{"owner": "ctxvault", "schema_version": strconv.Itoa(version.Schema)} {
			if err := sess.Query("INSERT INTO "+s.t(s.shared.Meta)+" (k, v) VALUES (?, ?)", k, v).WithContext(ctx).Exec(); err != nil {
				return err
			}
		}
	} else if owner != "ctxvault" {
		return fmt.Errorf("backend %q: table %s %w", s.cfg.Name, s.shared.Meta, backend.ErrForeignObject)
	}
	_ = sess.Query("SELECT v FROM " + s.t(s.shared.Meta) + " WHERE k = 'schema_version'").WithContext(ctx).Scan(&ver)
	if n, _ := strconv.Atoi(ver); n > version.Schema {
		return fmt.Errorf("backend %q: table %s %w (%d; this build writes %d)", s.cfg.Name, s.shared.Meta, backend.ErrNewerSchema, n, version.Schema)
	} else if n < version.Schema {
		return fmt.Errorf("backend %q: table %s %w (%d; this build writes %d): export with the earlier release and import here, or use another prefix", s.cfg.Name, s.shared.Meta, backend.ErrOlderSchema, n, version.Schema)
	}
	if !s.cfg.PerNamespace {
		_, err := s.tables(ctx, "")
		return err
	}
	return nil
}

const headDef = "ns text, id text, ver bigint, root text, bytes bigint, count int, ctype text, strategy text, node text, labels map<text, text>, created_ms bigint, updated_ms bigint"
const headCols = "ns, id, ver, root, bytes, count, ctype, strategy, node, labels, created_ms, updated_ms"

func (s *store) table(ctx context.Context, name, def, cols string) error {
	probe := func() error {
		return s.sess.Query("SELECT " + cols + " FROM " + s.t(name) + " LIMIT 1").WithContext(ctx).Exec()
	}
	if err := probe(); err == nil {
		return nil
	}
	if !s.cfg.AutoCreate {
		return fmt.Errorf("backend %q: table %s.%s is missing or lacks the expected columns, and auto_create is off", s.cfg.Name, s.keyspace, name)
	}
	if err := s.sess.Query("CREATE TABLE IF NOT EXISTS " + s.t(name) + " (" + def + ")").WithContext(ctx).Exec(); err != nil {
		return fmt.Errorf("backend %q: creating table %s: %w", s.cfg.Name, name, err)
	}
	if err := probe(); err != nil {
		return fmt.Errorf("backend %q: table %s %w (it lacks the expected columns); set another prefix or template", s.cfg.Name, name, backend.ErrForeignObject)
	}
	return nil
}

func (s *store) tables(ctx context.Context, ns string) (naming.Layout, error) {
	key := ns
	if !s.cfg.PerNamespace {
		key = ""
	}
	s.mu.Lock()
	l, ok := s.ready[key]
	s.mu.Unlock()
	if ok {
		return l, nil
	}
	l = s.shared
	if s.cfg.PerNamespace {
		var err error
		if l, err = naming.For("cassandra", s.cfg.Template, s.cfg.Prefix, ns, true); err != nil {
			return l, err
		}
	}
	if err := s.table(ctx, l.Contexts, headDef+", map text, PRIMARY KEY ((ns, id))", headCols+", map"); err != nil {
		return l, err
	}
	if err := s.table(ctx, l.Index, headDef+", PRIMARY KEY ((ns), id)", headCols); err != nil {
		return l, err
	}
	if ns != "" {
		if err := s.sess.Query("INSERT INTO "+s.t(s.shared.Meta)+" (k, v) VALUES (?, ?)", "ns:"+ns, ns).WithContext(ctx).Exec(); err != nil {
			return l, err
		}
	}
	s.mu.Lock()
	s.ready[key] = l
	s.mu.Unlock()
	return l, nil
}

func (s *store) Ensure(ctx context.Context, ns string) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	_, err := s.tables(ctx, ns)
	if err == nil && !s.cfg.PerNamespace {
		err = s.sess.Query("INSERT INTO "+s.t(s.shared.Meta)+" (k, v) VALUES (?, ?)", "ns:"+ns, ns).WithContext(ctx).Exec()
	}
	return err
}

func (s *store) Put(ctx context.Context, m *model.Manifest) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	l, err := s.tables(ctx, m.Namespace)
	if err != nil {
		return err
	}
	cmap, err := chunkmap.Text(m.Refs, m.Marks)
	if err != nil {
		return err
	}
	// Keep the creation time of an existing context.
	var created int64
	if err := s.sess.Query("SELECT created_ms FROM "+s.t(l.Contexts)+" WHERE ns = ? AND id = ?", m.Namespace, m.ID).WithContext(ctx).Scan(&created); err != nil || created == 0 {
		created = m.CreatedMs
	}
	// Two plain writes, not a batch: servers refuse batches above a size
	// threshold (50 KB by default), which a large map exceeds. Both writes
	// carry the version as their timestamp, so repeating them is harmless
	// and the newest version wins in each table.
	args := []any{m.Namespace, m.ID, m.Version, m.Root, m.Bytes, len(m.Refs), m.ContentType, m.Strategy, m.Node, m.Labels, created, m.UpdatedMs}
	if err := s.sess.Query("INSERT INTO "+s.t(l.Contexts)+" ("+headCols+", map) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) USING TIMESTAMP ?", append(append([]any{}, args...), cmap, m.Version)...).WithContext(ctx).Exec(); err != nil {
		return err
	}
	return s.sess.Query("INSERT INTO "+s.t(l.Index)+" ("+headCols+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) USING TIMESTAMP ?", append(args, m.Version)...).WithContext(ctx).Exec()
}

func scanHead(sc interface{ Scan(...any) bool }) (model.Head, bool) {
	var h model.Head
	ok := sc.Scan(&h.Namespace, &h.ID, &h.Version, &h.Root, &h.Bytes, &h.Chunks, &h.ContentType, &h.Strategy, &h.Node, &h.Labels, &h.CreatedMs, &h.UpdatedMs)
	return h, ok
}

func (s *store) Get(ctx context.Context, ns, id string) (*model.Manifest, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	l, err := s.tables(ctx, ns)
	if err != nil {
		return nil, err
	}
	var h model.Head
	var chunks string
	err = s.sess.Query("SELECT "+headCols+", map FROM "+s.t(l.Contexts)+" WHERE ns = ? AND id = ?", ns, id).WithContext(ctx).
		Scan(&h.Namespace, &h.ID, &h.Version, &h.Root, &h.Bytes, &h.Chunks, &h.ContentType, &h.Strategy, &h.Node, &h.Labels, &h.CreatedMs, &h.UpdatedMs, &chunks)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, model.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	refs, marks, err := chunkmap.DecodeText(chunks, h.Bytes)
	if err != nil {
		return nil, fmt.Errorf("backend %q: context %s/%s: %w", s.cfg.Name, ns, id, err)
	}
	return &model.Manifest{Head: h, Refs: refs, Marks: marks}, nil
}

func (s *store) Delete(ctx context.Context, ns, id string) (bool, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	l, err := s.tables(ctx, ns)
	if err != nil {
		return false, err
	}
	var ver int64
	err = s.sess.Query("SELECT ver FROM "+s.t(l.Contexts)+" WHERE ns = ? AND id = ?", ns, id).WithContext(ctx).Scan(&ver)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The tombstone must be newer than the version it removes, even when
	// this node's clock is behind the writer's.
	ts := max(time.Now().UnixMicro(), ver+1)
	b := s.sess.NewBatch(gocql.LoggedBatch).WithContext(ctx)
	b.Query("DELETE FROM "+s.t(l.Contexts)+" USING TIMESTAMP ? WHERE ns = ? AND id = ?", ts, ns, id)
	b.Query("DELETE FROM "+s.t(l.Index)+" USING TIMESTAMP ? WHERE ns = ? AND id = ?", ts, ns, id)
	return true, s.sess.ExecuteBatch(b)
}

func (s *store) List(ctx context.Context, ns, after string, limit int) ([]model.Head, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	l, err := s.tables(ctx, ns)
	if err != nil {
		return nil, err
	}
	it := s.sess.Query("SELECT "+headCols+" FROM "+s.t(l.Index)+" WHERE ns = ? AND id > ? LIMIT ?", ns, after, limit).WithContext(ctx).Iter()
	var out []model.Head
	for {
		h, ok := scanHead(it)
		if !ok {
			break
		}
		out = append(out, h)
	}
	return out, it.Close()
}

func (s *store) Namespaces(ctx context.Context) ([]string, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	it := s.sess.Query("SELECT k, v FROM " + s.t(s.shared.Meta)).WithContext(ctx).Iter()
	var k, v string
	var out []string
	for it.Scan(&k, &v) {
		if strings.HasPrefix(k, "ns:") {
			out = append(out, v)
		}
	}
	return out, it.Close()
}

func (s *store) Refs(ctx context.Context, fn func(string) error) error {
	tables := []string{s.shared.Contexts}
	if s.cfg.PerNamespace {
		tables = nil
		it := s.sess.Query("SELECT k, v FROM " + s.t(s.shared.Meta)).WithContext(ctx).Iter()
		var k, v string
		for it.Scan(&k, &v) {
			if strings.HasPrefix(k, "ns:") {
				l, err := naming.For("cassandra", s.cfg.Template, s.cfg.Prefix, v, true)
				if err != nil {
					it.Close()
					return err
				}
				tables = append(tables, l.Contexts)
			}
		}
		if err := it.Close(); err != nil {
			return err
		}
	}
	for _, t := range tables {
		it := s.sess.Query("SELECT bytes, map FROM " + s.t(t)).WithContext(ctx).PageSize(500).Iter()
		var chunks string
		var total int64
		for it.Scan(&total, &chunks) {
			refs, err := chunkmap.FromText(chunks, total)
			if err != nil {
				it.Close()
				return err
			}
			for _, r := range refs {
				if err := fn(r.Address); err != nil {
					it.Close()
					return err
				}
			}
		}
		if err := it.Close(); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) RegisterNode(ctx context.Context, n model.Node) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.sess.Query("INSERT INTO "+s.t(s.shared.Nodes)+" (node_id, url, updated_ms) VALUES (?, ?, ?)", n.ID, n.URL, n.UpdatedMs).WithContext(ctx).Exec()
}

func (s *store) Nodes(ctx context.Context) ([]model.Node, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	it := s.sess.Query("SELECT node_id, url, updated_ms FROM " + s.t(s.shared.Nodes)).WithContext(ctx).Iter()
	var out []model.Node
	var n model.Node
	for it.Scan(&n.ID, &n.URL, &n.UpdatedMs) {
		out = append(out, n)
	}
	return out, it.Close()
}
