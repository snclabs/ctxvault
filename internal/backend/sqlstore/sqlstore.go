// Package sqlstore stores context mappings in SQL databases through
// database/sql: PostgreSQL and the databases that speak its protocol,
// MySQL and MariaDB and the ones that speak theirs, Oracle, SQL Server and
// SQLite. Each database family is a dialect; the driver of each family is
// compiled in only without its exclusion build tag (docs/drivers.md).
//
// Tables (names from the configured template):
//
//	contexts  one row per context, primary key (ns, ctx_id): the head fields
//	          and chunk_map, the whole ordered address list as one value
//	          (package chunkmap)
//	meta      key/value rows: schema version, namespaces in use
//	nodes     node id -> URL
//
// A write replaces the row only if the stored version is older, in one
// transaction.
package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/chunkmap"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/naming"
	"github.com/snclabs/ctxvault/internal/version"
)

// Column widths. Keys are ASCII, so widths are bytes.
const (
	wNS    = model.MaxNamespace
	wID    = model.MaxID
	wAddr  = 64
	wCType = model.MaxCType
	wStrat = 16
	wNode  = 64
	wLabel = 4000
	wURL   = 512
	wKey   = 96
	wVal   = 256
)

var headCols = []string{"ns", "ctx_id", "ver", "root_addr", "total_bytes", "chunk_count", "content_type", "strategy", "node_id", "labels", "created_ms", "updated_ms"}

// fullCols are the head columns and the chunk map.
var fullCols = append(append([]string{}, headCols...), "chunk_map")

type store struct {
	cfg backend.Config
	d   *dialect
	db  *sql.DB

	mu      sync.Mutex
	ensured map[string]naming.Layout // namespace -> layout, once created/checked
	shared  naming.Layout
}

func register(d *dialect, aliases []string, module string, prepare func(backend.Config) (string, error)) {
	backend.Register(&backend.Kind{
		Name: d.kind, Aliases: aliases, Module: module,
		New: func(c backend.Config) (backend.Backend, error) {
			dsn, err := prepare(c)
			if err != nil {
				return nil, fmt.Errorf("backend %q: %w", c.Name, err)
			}
			db, err := sql.Open(d.driver, dsn)
			if err != nil {
				return nil, fmt.Errorf("backend %q: %w", c.Name, err)
			}
			if c.MaxOpen > 0 {
				db.SetMaxOpenConns(c.MaxOpen)
			}
			if c.MaxIdle > 0 {
				db.SetMaxIdleConns(c.MaxIdle)
			}
			if c.ConnLifetime > 0 {
				db.SetConnMaxLifetime(c.ConnLifetime)
			}
			s := &store{cfg: c, d: d, db: db, ensured: map[string]naming.Layout{}}
			if s.shared, err = s.layout(""); err != nil {
				db.Close()
				return nil, fmt.Errorf("backend %q: %w", c.Name, err)
			}
			return s, nil
		},
	})
}

func (s *store) layout(ns string) (naming.Layout, error) {
	return naming.For(s.d.kind, s.cfg.Template, s.cfg.Prefix, ns, s.cfg.PerNamespace && ns != "")
}

// t qualifies a table name with the configured schema.
func (s *store) t(name string) string {
	if s.cfg.Schema == "" || s.d.kind == "sqlite" {
		return s.d.quote(name)
	}
	return s.d.quote(s.cfg.Schema) + "." + s.d.quote(name)
}

func (s *store) cols(cs []string) string {
	q := make([]string, len(cs))
	for i, c := range cs {
		q[i] = s.d.quote(c)
	}
	return strings.Join(q, ", ")
}

func (s *store) ph(from, n int) string {
	p := make([]string, n)
	for i := range p {
		p[i] = s.d.ph(from + i + 1)
	}
	return strings.Join(p, ", ")
}

func (s *store) Ping(ctx context.Context) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.db.PingContext(ctx)
}

func (s *store) Close() error { return s.db.Close() }

func (s *store) Layout() map[string]string {
	l := s.shared
	m := map[string]string{"meta": l.Meta, "nodes": l.Nodes}
	if s.cfg.PerNamespace {
		t, _ := naming.For(s.d.kind, s.cfg.Template, s.cfg.Prefix, "<namespace>", true)
		m["contexts"] = t.Contexts
	} else {
		m["contexts"] = l.Contexts
	}
	if s.cfg.Schema != "" {
		m["schema"] = s.cfg.Schema
	}
	return m
}

// ---- schema ----------------------------------------------------------------

func (s *store) Open(ctx context.Context) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("backend %q: cannot connect to %s: %w", s.cfg.Name, backend.RedactDSN(s.cfg.DSN), err)
	}
	if s.cfg.AutoCreate && s.cfg.Schema != "" && s.d.createSchema != nil {
		if _, err := s.db.ExecContext(ctx, s.d.createSchema(s.cfg.Schema)); err != nil && !s.d.exists(err) {
			return fmt.Errorf("backend %q: creating schema %s: %w", s.cfg.Name, s.cfg.Schema, err)
		}
	}
	l := s.shared
	if err := s.table(ctx, l.Meta, s.metaDDL(l.Meta), []string{"k", "v"}); err != nil {
		return err
	}
	if err := s.table(ctx, l.Nodes, s.nodesDDL(l.Nodes), []string{"node_id", "url", "updated_ms"}); err != nil {
		return err
	}
	if err := s.checkSchemaVersion(ctx, l.Meta); err != nil {
		return err
	}
	if !s.cfg.PerNamespace {
		if err := s.contextTables(ctx, l); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) metaDDL(t string) string {
	return fmt.Sprintf("CREATE TABLE %s (%s %s NOT NULL, %s %s, PRIMARY KEY (%s))%s",
		s.t(t), s.d.quote("k"), s.d.varchar(wKey), s.d.quote("v"), s.d.varchar(wVal), s.d.quote("k"), s.d.tableSuffix)
}

func (s *store) nodesDDL(t string) string {
	// url is nullable: Oracle stores an empty string as NULL.
	return fmt.Sprintf("CREATE TABLE %s (%s %s NOT NULL, %s %s, %s %s NOT NULL, PRIMARY KEY (%s))%s",
		s.t(t), s.d.quote("node_id"), s.d.varchar(wNode), s.d.quote("url"), s.d.varchar(wURL),
		s.d.quote("updated_ms"), s.d.bigint, s.d.quote("node_id"), s.d.tableSuffix)
}

func (s *store) headDDL(t string) string {
	q, v, b := s.d.quote, s.d.varchar, s.d.bigint
	return fmt.Sprintf("CREATE TABLE %s (%s %s NOT NULL, %s %s NOT NULL, %s %s NOT NULL, %s %s NOT NULL, %s %s NOT NULL, %s %s NOT NULL, %s %s, %s %s NOT NULL, %s %s NOT NULL, %s %s, %s %s NOT NULL, %s %s NOT NULL, %s %s NOT NULL, PRIMARY KEY (%s, %s))%s",
		s.t(t),
		q("ns"), v(wNS), q("ctx_id"), v(wID), q("ver"), b, q("root_addr"), v(wAddr), q("total_bytes"), b, q("chunk_count"), b,
		q("content_type"), v(wCType), q("strategy"), v(wStrat), q("node_id"), v(wNode), q("labels"), v(wLabel),
		q("created_ms"), b, q("updated_ms"), b, q("chunk_map"), s.d.bigText, q("ns"), q("ctx_id"), s.d.tableSuffix)
}

// table makes sure a table exists with the expected columns: it uses an
// existing one only when every column is there, and creates a missing one
// when auto_create is on.
func (s *store) table(ctx context.Context, name, ddl string, cols []string) error {
	probe := "SELECT " + s.cols(cols) + " FROM " + s.t(name) + " WHERE 1=0"
	rows, err := s.db.QueryContext(ctx, probe)
	if err == nil {
		rows.Close()
		return nil
	}
	// Does the table exist at all? If so, it lacks our columns.
	if r2, err2 := s.db.QueryContext(ctx, "SELECT * FROM "+s.t(name)+" WHERE 1=0"); err2 == nil {
		r2.Close()
		return fmt.Errorf("backend %q: table %s %w (it lacks the expected columns); set another prefix or template", s.cfg.Name, name, backend.ErrForeignObject)
	}
	if !s.cfg.AutoCreate {
		return fmt.Errorf("backend %q: table %s does not exist and auto_create is off: %w", s.cfg.Name, name, err)
	}
	if _, err := s.db.ExecContext(ctx, ddl); err != nil && !s.d.exists(err) {
		return fmt.Errorf("backend %q: creating table %s: %w", s.cfg.Name, name, err)
	}
	rows, err = s.db.QueryContext(ctx, probe)
	if err != nil {
		return fmt.Errorf("backend %q: table %s is not usable after creating it: %w", s.cfg.Name, name, err)
	}
	rows.Close()
	return nil
}

func (s *store) contextTables(ctx context.Context, l naming.Layout) error {
	return s.table(ctx, l.Contexts, s.headDDL(l.Contexts), fullCols)
}

func (s *store) checkSchemaVersion(ctx context.Context, meta string) error {
	var v sql.NullString
	err := s.db.QueryRowContext(ctx, "SELECT "+s.d.quote("v")+" FROM "+s.t(meta)+" WHERE "+s.d.quote("k")+" = "+s.d.ph(1), "schema_version").Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.db.ExecContext(ctx, "INSERT INTO "+s.t(meta)+" ("+s.cols([]string{"k", "v"})+") VALUES ("+s.ph(0, 2)+")", "schema_version", strconv.Itoa(version.Schema))
		if err != nil && !s.d.duplicate(err) {
			return fmt.Errorf("backend %q: writing the schema version: %w", s.cfg.Name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("backend %q: reading the schema version: %w", s.cfg.Name, err)
	}
	n, _ := strconv.Atoi(v.String)
	if n > version.Schema {
		return fmt.Errorf("backend %q: table %s %w (%d; this build writes %d)", s.cfg.Name, meta, backend.ErrNewerSchema, n, version.Schema)
	}
	if n < version.Schema {
		return fmt.Errorf("backend %q: table %s %w (%d; this build writes %d): export with the earlier release and import here, or use another prefix", s.cfg.Name, meta, backend.ErrOlderSchema, n, version.Schema)
	}
	return nil
}

// Ensure prepares a namespace. With the shared layout it only returns the
// shared tables.
func (s *store) Ensure(ctx context.Context, ns string) error {
	_, err := s.tablesFor(ctx, ns)
	return err
}

func (s *store) tablesFor(ctx context.Context, ns string) (naming.Layout, error) {
	if !s.cfg.PerNamespace {
		return s.shared, nil
	}
	s.mu.Lock()
	l, ok := s.ensured[ns]
	s.mu.Unlock()
	if ok {
		return l, nil
	}
	l, err := s.layout(ns)
	if err != nil {
		return l, err
	}
	cctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	if err := s.contextTables(cctx, l); err != nil {
		return l, err
	}
	// Record the namespace so that a scan over all contexts can find it.
	_, err = s.db.ExecContext(cctx, "INSERT INTO "+s.t(s.shared.Meta)+" ("+s.cols([]string{"k", "v"})+") VALUES ("+s.ph(0, 2)+")", "ns:"+ns, ns)
	if err != nil && !s.d.duplicate(err) {
		return l, fmt.Errorf("backend %q: recording namespace %s: %w", s.cfg.Name, ns, err)
	}
	s.mu.Lock()
	s.ensured[ns] = l
	s.mu.Unlock()
	return l, nil
}

// ---- writes ------------------------------------------------------------

// retryable reports errors that mean "the transaction lost a race; run it
// again": deadlocks, serialization failures, lock timeouts and busy files.
func retryable(err error) bool {
	return errHas(err, "deadlock", "40001", "40p01", "1213", "1205", "ora-00060", "ora-08177",
		"could not serialize", "database is locked", "sqlite_busy", "lock wait timeout")
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func labelsJSON(l map[string]string) any {
	if len(l) == 0 {
		return nil
	}
	b, _ := json.Marshal(l)
	return string(b)
}

func (s *store) Put(ctx context.Context, m *model.Manifest) error {
	l, err := s.tablesFor(ctx, m.Namespace)
	if err != nil {
		return err
	}
	// A unique-key race on the first insert of a head aborts the whole
	// transaction in some databases; deadlocks, serialization failures and
	// busy databases abort it too. Each is retried with a short, growing,
	// jittered pause; the version check makes a retry safe.
	for attempt := 0; ; attempt++ {
		err := s.put(ctx, l, m)
		if err == nil || attempt >= 8 || !(s.d.duplicate(err) || retryable(err)) {
			return err
		}
		pause := time.Duration(1<<min(attempt, 6))*time.Millisecond + time.Duration(rand.Int64N(int64(5*time.Millisecond)))
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

func (s *store) put(ctx context.Context, l naming.Layout, m *model.Manifest) (err error) {
	cmap, err := chunkmap.Text(m.Refs, m.Marks)
	if err != nil {
		return err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tx.Rollback()
		}
	}()
	q := s.d.quote
	// Move the row forward only: the version check and the write are one statement.
	set := []string{"ver", "root_addr", "total_bytes", "chunk_count", "content_type", "strategy", "node_id", "labels", "updated_ms", "chunk_map"}
	parts := make([]string, len(set))
	for i, c := range set {
		parts[i] = q(c) + " = " + s.d.ph(i+1)
	}
	n := len(set)
	upd := "UPDATE " + s.t(l.Contexts) + " SET " + strings.Join(parts, ", ") +
		" WHERE " + q("ns") + " = " + s.d.ph(n+1) + " AND " + q("ctx_id") + " = " + s.d.ph(n+2) + " AND " + q("ver") + " < " + s.d.ph(n+3)
	res, err := tx.ExecContext(ctx, upd, m.Version, m.Root, m.Bytes, int64(len(m.Refs)), nullable(m.ContentType), m.Strategy, m.Node, labelsJSON(m.Labels), m.UpdatedMs, s.d.bindText(cmap),
		m.Namespace, m.ID, m.Version)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		var cur int64
		e := tx.QueryRowContext(ctx, "SELECT "+q("ver")+" FROM "+s.t(l.Contexts)+" WHERE "+q("ns")+" = "+s.d.ph(1)+" AND "+q("ctx_id")+" = "+s.d.ph(2), m.Namespace, m.ID).Scan(&cur)
		switch {
		case e == nil:
			err = model.ErrStale
			return err
		case !errors.Is(e, sql.ErrNoRows):
			err = e
			return err
		}
		ins := "INSERT INTO " + s.t(l.Contexts) + " (" + s.cols(fullCols) + ") VALUES (" + s.ph(0, len(fullCols)) + ")"
		if _, err = tx.ExecContext(ctx, ins, m.Namespace, m.ID, m.Version, m.Root, m.Bytes, int64(len(m.Refs)), nullable(m.ContentType), m.Strategy, m.Node, labelsJSON(m.Labels), m.CreatedMs, m.UpdatedMs, s.d.bindText(cmap)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *store) Delete(ctx context.Context, ns, id string) (bool, error) {
	l, err := s.tablesFor(ctx, ns)
	if err != nil {
		return false, err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	q := s.d.quote
	res, err := s.db.ExecContext(ctx, "DELETE FROM "+s.t(l.Contexts)+" WHERE "+q("ns")+" = "+s.d.ph(1)+" AND "+q("ctx_id")+" = "+s.d.ph(2), ns, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---- reads ---------------------------------------------------------------

func (s *store) scanHead(sc interface{ Scan(...any) error }) (model.Head, error) {
	var h model.Head
	var ctype, labels sql.NullString
	var chunks int64
	err := sc.Scan(&h.Namespace, &h.ID, &h.Version, &h.Root, &h.Bytes, &chunks, &ctype, &h.Strategy, &h.Node, &labels, &h.CreatedMs, &h.UpdatedMs)
	if err != nil {
		return h, err
	}
	h.Chunks = int(chunks)
	h.ContentType = ctype.String
	if labels.Valid && labels.String != "" {
		json.Unmarshal([]byte(labels.String), &h.Labels)
	}
	return h, nil
}

func (s *store) Get(ctx context.Context, ns, id string) (*model.Manifest, error) {
	l, err := s.tablesFor(ctx, ns)
	if err != nil {
		return nil, err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	q := s.d.quote
	row := s.db.QueryRowContext(ctx, "SELECT "+s.cols(fullCols)+" FROM "+s.t(l.Contexts)+" WHERE "+q("ns")+" = "+s.d.ph(1)+" AND "+q("ctx_id")+" = "+s.d.ph(2), ns, id)
	var h model.Head
	var ctype, labels sql.NullString
	var chunks int64
	dest, text := s.d.scanText()
	err = row.Scan(&h.Namespace, &h.ID, &h.Version, &h.Root, &h.Bytes, &chunks, &ctype, &h.Strategy, &h.Node, &labels, &h.CreatedMs, &h.UpdatedMs, dest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	h.Chunks = int(chunks)
	h.ContentType = ctype.String
	if labels.Valid && labels.String != "" {
		json.Unmarshal([]byte(labels.String), &h.Labels)
	}
	refs, marks, err := chunkmap.DecodeText(text(), h.Bytes)
	if err != nil {
		return nil, fmt.Errorf("backend %q: context %s/%s: %w", s.cfg.Name, ns, id, err)
	}
	return &model.Manifest{Head: h, Refs: refs, Marks: marks}, nil
}

// Scan streams every record of a namespace with one query.
func (s *store) Scan(ctx context.Context, ns string, fn func(*model.Manifest) error) error {
	l, err := s.tablesFor(ctx, ns)
	if err != nil {
		return err
	}
	q := s.d.quote
	rows, err := s.db.QueryContext(ctx, "SELECT "+s.cols(fullCols)+" FROM "+s.t(l.Contexts)+" WHERE "+q("ns")+" = "+s.d.ph(1)+" ORDER BY "+q("ctx_id"), ns)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var h model.Head
		var ctype, labels sql.NullString
		var chunks int64
		dest, text := s.d.scanText()
		if err := rows.Scan(&h.Namespace, &h.ID, &h.Version, &h.Root, &h.Bytes, &chunks, &ctype, &h.Strategy, &h.Node, &labels, &h.CreatedMs, &h.UpdatedMs, dest); err != nil {
			return err
		}
		h.Chunks = int(chunks)
		h.ContentType = ctype.String
		if labels.Valid && labels.String != "" {
			json.Unmarshal([]byte(labels.String), &h.Labels)
		}
		refs, marks, err := chunkmap.DecodeText(text(), h.Bytes)
		if err != nil {
			return fmt.Errorf("backend %q: context %s/%s: %w", s.cfg.Name, ns, h.ID, err)
		}
		if err := fn(&model.Manifest{Head: h, Refs: refs, Marks: marks}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *store) List(ctx context.Context, ns, after string, limit int) ([]model.Head, error) {
	l, err := s.tablesFor(ctx, ns)
	if err != nil {
		return nil, err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	q := s.d.quote
	// No "ctx_id > ''" for the first page: Oracle treats an empty string as
	// NULL, and a comparison with NULL matches no row.
	where, args := " WHERE "+q("ns")+" = "+s.d.ph(1), []any{ns}
	if after != "" {
		where += " AND " + q("ctx_id") + " > " + s.d.ph(2)
		args = append(args, after)
	}
	query := s.d.limit("SELECT "+s.cols(headCols)+" FROM "+s.t(l.Contexts)+where+" ORDER BY "+q("ctx_id"), limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Head
	for rows.Next() {
		h, err := s.scanHead(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *store) Refs(ctx context.Context, fn func(string) error) error {
	tables := []string{s.shared.Contexts}
	if s.cfg.PerNamespace {
		tables = nil
		nss, err := s.namespaces(ctx)
		if err != nil {
			return err
		}
		for _, ns := range nss {
			l, err := s.layout(ns)
			if err != nil {
				return err
			}
			tables = append(tables, l.Contexts)
		}
	}
	for _, t := range tables {
		if err := s.refsOf(ctx, t, fn); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) refsOf(ctx context.Context, table string, fn func(string) error) error {
	q := s.d.quote
	rows, err := s.db.QueryContext(ctx, "SELECT "+q("total_bytes")+", "+q("chunk_map")+" FROM "+s.t(table))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var total int64
		dest, text := s.d.scanText()
		if err := rows.Scan(&total, dest); err != nil {
			return err
		}
		refs, err := chunkmap.FromText(text(), total)
		if err != nil {
			return err
		}
		for _, r := range refs {
			if err := fn(r.Address); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

// Namespaces lists namespaces recorded in meta and, with the shared layout,
// those present in the contexts table.
func (s *store) Namespaces(ctx context.Context) ([]string, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	seen := map[string]bool{}
	nss, err := s.namespaces(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nss {
		seen[n] = true
	}
	if !s.cfg.PerNamespace {
		rows, err := s.db.QueryContext(ctx, "SELECT DISTINCT "+s.d.quote("ns")+" FROM "+s.t(s.shared.Contexts))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return nil, err
			}
			seen[n] = true
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

func (s *store) namespaces(ctx context.Context) ([]string, error) {
	q := s.d.quote
	rows, err := s.db.QueryContext(ctx, "SELECT "+q("v")+" FROM "+s.t(s.shared.Meta)+" WHERE "+q("k")+" LIKE "+s.d.ph(1), "ns:%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v sql.NullString
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		if v.Valid {
			out = append(out, v.String)
		}
	}
	return out, rows.Err()
}

// ---- nodes -----------------------------------------------------------------

func (s *store) RegisterNode(ctx context.Context, n model.Node) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	q := s.d.quote
	t := s.t(s.shared.Nodes)
	res, err := s.db.ExecContext(ctx, "UPDATE "+t+" SET "+q("url")+" = "+s.d.ph(1)+", "+q("updated_ms")+" = "+s.d.ph(2)+" WHERE "+q("node_id")+" = "+s.d.ph(3), nullable(n.URL), n.UpdatedMs, n.ID)
	if err != nil {
		return err
	}
	if k, _ := res.RowsAffected(); k > 0 {
		return nil
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO "+t+" ("+s.cols([]string{"node_id", "url", "updated_ms"})+") VALUES ("+s.ph(0, 3)+")", n.ID, nullable(n.URL), n.UpdatedMs)
	if err != nil && s.d.duplicate(err) {
		return nil
	}
	return err
}

func (s *store) Nodes(ctx context.Context) ([]model.Node, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, "SELECT "+s.cols([]string{"node_id", "url", "updated_ms"})+" FROM "+s.t(s.shared.Nodes))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Node
	for rows.Next() {
		var n model.Node
		var u sql.NullString
		if err := rows.Scan(&n.ID, &u, &n.UpdatedMs); err != nil {
			return nil, err
		}
		n.URL = u.String
		out = append(out, n)
	}
	return out, rows.Err()
}
