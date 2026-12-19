//go:build !no_redis

// Package redisstore stores context mappings in Redis and the servers that
// speak its protocol (Valkey, KeyDB, Dragonfly), standalone, in cluster mode
// or behind Sentinel.
//
// Keys (names from the configured template; {ns} is a hash tag, so every key
// of one namespace lives in one cluster slot and a write can be atomic):
//
//	<contexts>:{ns}:<id>  hash    head fields
//	<chunks>:{ns}:<id>    string  one line per chunk: "address offset size"
//	<index>:{ns}          zset    context ids of the namespace, for listing
//	<meta>                hash    schema_version
//	<meta>:namespaces     set     namespaces in use
//	<nodes>               hash    node id -> JSON {url, updated_ms}
//
// A write runs as one server-side script that applies only when the stored
// version is older.
package redisstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"

	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/naming"
	"github.com/snclabs/ctxvault/internal/version"
)

func init() {
	backend.Register(&backend.Kind{
		Name: "redis", Aliases: []string{"valkey", "keydb", "dragonfly", "redis-cluster", "redis-sentinel"},
		Module: "github.com/redis/go-redis/v9",
		New:    newStore,
	})
}

type store struct {
	cfg    backend.Config
	c      redis.UniversalClient
	shared naming.Layout
	mu     sync.Mutex
	known  map[string]naming.Layout
}

// Versions are compared as fixed-width decimal strings: Lua numbers are
// doubles and cannot hold every 64-bit version exactly.
var putScript = redis.NewScript(`
local function pad(s) return string.rep('0', 20 - #s) .. s end
local cur = redis.call('HGET', KEYS[1], 'ver')
if cur and pad(cur) >= pad(ARGV[1]) then return 0 end
local created = redis.call('HGET', KEYS[1], 'created')
if not created then created = ARGV[9] end
redis.call('DEL', KEYS[1])
redis.call('HSET', KEYS[1], 'ver', ARGV[1], 'root', ARGV[2], 'bytes', ARGV[3], 'count', ARGV[4],
  'ctype', ARGV[5], 'strategy', ARGV[6], 'node', ARGV[7], 'labels', ARGV[8], 'created', created, 'updated', ARGV[10])
redis.call('SET', KEYS[2], ARGV[11])
redis.call('ZADD', KEYS[3], 0, ARGV[12])
return 1
`)

var delScript = redis.NewScript(`
local n = redis.call('DEL', KEYS[1])
redis.call('DEL', KEYS[2])
redis.call('ZREM', KEYS[3], ARGV[1])
return n
`)

func newStore(c backend.Config) (backend.Backend, error) {
	opt, err := options(c)
	if err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	}
	s := &store{cfg: c, c: redis.NewUniversalClient(opt), known: map[string]naming.Layout{}}
	if s.shared, err = naming.For("redis", c.Template, c.Prefix, "", false); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	}
	return s, nil
}

// options reads redis://, rediss:// (TLS) and, with options.mode, cluster
// and sentinel forms:
//
//	mode: cluster    dsn: redis://user:pass@host1:6379?addr=host2:6379&addr=host3:6379
//	mode: sentinel   dsn: redis://user:pass@sentinel1:26379/0?addr=sentinel2:26379  options.master_name: mymaster
func options(c backend.Config) (*redis.UniversalOptions, error) {
	mode := strings.ToLower(c.Options["mode"])
	if mode == "" {
		switch c.Kind {
		case "redis-cluster":
			mode = "cluster"
		case "redis-sentinel":
			mode = "sentinel"
		default:
			mode = "standalone"
		}
	}
	u := &redis.UniversalOptions{}
	switch mode {
	case "standalone":
		o, err := redis.ParseURL(c.DSN)
		if err != nil {
			return nil, fmt.Errorf("dsn: %v", err)
		}
		u.Addrs = []string{o.Addr}
		u.Username, u.Password, u.DB, u.TLSConfig = o.Username, o.Password, o.DB, o.TLSConfig
	case "cluster":
		o, err := redis.ParseClusterURL(c.DSN)
		if err != nil {
			return nil, fmt.Errorf("dsn: %v", err)
		}
		u.Addrs = o.Addrs
		u.Username, u.Password, u.TLSConfig = o.Username, o.Password, o.TLSConfig
		u.IsClusterMode = true
	case "sentinel":
		o, err := redis.ParseClusterURL(c.DSN)
		if err != nil {
			return nil, fmt.Errorf("dsn: %v", err)
		}
		if c.Options["master_name"] == "" {
			return nil, errors.New("options.master_name is required with mode: sentinel")
		}
		u.Addrs = o.Addrs
		u.MasterName = c.Options["master_name"]
		u.Username, u.Password, u.TLSConfig = o.Username, o.Password, o.TLSConfig
		u.SentinelUsername, u.SentinelPassword = c.Options["sentinel_username"], c.Options["sentinel_password"]
		if db := c.Options["db"]; db != "" {
			n, err := strconv.Atoi(db)
			if err != nil {
				return nil, fmt.Errorf("options.db: %v", err)
			}
			u.DB = n
		}
	default:
		return nil, fmt.Errorf("options.mode %q: use standalone, cluster or sentinel", mode)
	}
	if t, err := c.TLS.Config(); err != nil {
		return nil, err
	} else if t != nil {
		u.TLSConfig = t
	}
	if c.MaxOpen > 0 {
		u.PoolSize = c.MaxOpen
	}
	if c.MaxIdle > 0 {
		u.MaxIdleConns = c.MaxIdle
	}
	if c.ConnLifetime > 0 {
		u.ConnMaxLifetime = c.ConnLifetime
	}
	if c.Timeout > 0 {
		u.DialTimeout, u.ReadTimeout, u.WriteTimeout = c.Timeout, c.Timeout, c.Timeout
	}
	return u, nil
}

func (s *store) layout(ns string) (naming.Layout, error) {
	if !s.cfg.PerNamespace {
		return s.shared, nil
	}
	s.mu.Lock()
	l, ok := s.known[ns]
	s.mu.Unlock()
	if ok {
		return l, nil
	}
	l, err := naming.For("redis", s.cfg.Template, s.cfg.Prefix, ns, true)
	if err != nil {
		return l, err
	}
	s.mu.Lock()
	s.known[ns] = l
	s.mu.Unlock()
	return l, nil
}

func tag(ns string) string { return ":{" + ns + "}" }

func (s *store) keys(ns, id string) (head, chunks, ids string, err error) {
	l, err := s.layout(ns)
	if err != nil {
		return
	}
	return l.Contexts + tag(ns) + ":" + id, l.Chunks + tag(ns) + ":" + id, l.Index + tag(ns), nil
}

func (s *store) Layout() map[string]string {
	l := s.shared
	if s.cfg.PerNamespace {
		l, _ = naming.For("redis", s.cfg.Template, s.cfg.Prefix, "<namespace>", true)
	}
	return map[string]string{
		"contexts": l.Contexts + ":{<namespace>}:<id>", "chunks": l.Chunks + ":{<namespace>}:<id>",
		"index": l.Index + ":{<namespace>}", "meta": s.shared.Meta, "nodes": s.shared.Nodes,
	}
}

func (s *store) Ping(ctx context.Context) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.c.Ping(ctx).Err()
}

func (s *store) Close() error { return s.c.Close() }

func (s *store) Open(ctx context.Context) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	if err := s.c.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("backend %q: cannot connect to %s: %w", s.cfg.Name, backend.RedactDSN(s.cfg.DSN), err)
	}
	meta := s.shared.Meta
	typ, err := s.c.Type(ctx, meta).Result()
	if err != nil {
		return fmt.Errorf("backend %q: %w", s.cfg.Name, err)
	}
	switch typ {
	case "none":
		if !s.cfg.AutoCreate {
			return fmt.Errorf("backend %q: key %s does not exist and auto_create is off", s.cfg.Name, meta)
		}
		if err := s.c.HSetNX(ctx, meta, "schema_version", version.Schema).Err(); err != nil {
			return fmt.Errorf("backend %q: %w", s.cfg.Name, err)
		}
	case "hash":
	default:
		return fmt.Errorf("backend %q: key %s %w (it is a %s); set another prefix or template", s.cfg.Name, meta, backend.ErrForeignObject, typ)
	}
	v, err := s.c.HGet(ctx, meta, "schema_version").Result()
	if errors.Is(err, redis.Nil) {
		return fmt.Errorf("backend %q: key %s %w (no schema_version field)", s.cfg.Name, meta, backend.ErrForeignObject)
	}
	if err != nil {
		return fmt.Errorf("backend %q: %w", s.cfg.Name, err)
	}
	if n, _ := strconv.Atoi(v); n > version.Schema {
		return fmt.Errorf("backend %q: key %s %w (%d; this build writes %d)", s.cfg.Name, meta, backend.ErrNewerSchema, n, version.Schema)
	}
	return nil
}

func (s *store) Ensure(ctx context.Context, ns string) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.c.SAdd(ctx, s.shared.Meta+":namespaces", ns).Err()
}

func pack(refs []model.ChunkRef) string {
	var b strings.Builder
	b.Grow(len(refs) * 80)
	for _, r := range refs {
		b.WriteString(r.Address)
		b.WriteByte(' ')
		b.WriteString(strconv.FormatInt(r.Offset, 10))
		b.WriteByte(' ')
		b.WriteString(strconv.FormatInt(r.Size, 10))
		b.WriteByte('\n')
	}
	return b.String()
}

func unpack(s string) ([]model.ChunkRef, error) {
	var out []model.ChunkRef
	for _, line := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("malformed chunk list line %q", line)
		}
		off, err1 := strconv.ParseInt(f[1], 10, 64)
		size, err2 := strconv.ParseInt(f[2], 10, 64)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("malformed chunk list line %q", line)
		}
		out = append(out, model.ChunkRef{Address: f[0], Offset: off, Size: size})
	}
	return out, nil
}

func (s *store) Put(ctx context.Context, m *model.Manifest) error {
	head, chunks, ids, err := s.keys(m.Namespace, m.ID)
	if err != nil {
		return err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	labels := ""
	if len(m.Labels) > 0 {
		b, _ := json.Marshal(m.Labels)
		labels = string(b)
	}
	n, err := putScript.Run(ctx, s.c, []string{head, chunks, ids},
		m.Version, m.Root, m.Bytes, len(m.Refs), m.ContentType, m.Strategy, m.Node, labels, m.CreatedMs, m.UpdatedMs, pack(m.Refs), m.ID).Int()
	if err != nil {
		return err
	}
	if n == 0 {
		return model.ErrStale
	}
	return nil
}

func headOf(ns, id string, f map[string]string) model.Head {
	h := model.Head{Namespace: ns, ID: id, Root: f["root"], ContentType: f["ctype"], Strategy: f["strategy"], Node: f["node"]}
	h.Version, _ = strconv.ParseInt(f["ver"], 10, 64)
	h.Bytes, _ = strconv.ParseInt(f["bytes"], 10, 64)
	h.Chunks, _ = strconv.Atoi(f["count"])
	h.CreatedMs, _ = strconv.ParseInt(f["created"], 10, 64)
	h.UpdatedMs, _ = strconv.ParseInt(f["updated"], 10, 64)
	if f["labels"] != "" {
		json.Unmarshal([]byte(f["labels"]), &h.Labels)
	}
	return h
}

func (s *store) Get(ctx context.Context, ns, id string) (*model.Manifest, error) {
	head, chunks, _, err := s.keys(ns, id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	var hc *redis.MapStringStringCmd
	var cc *redis.StringCmd
	_, err = s.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		hc = p.HGetAll(ctx, head)
		cc = p.Get(ctx, chunks)
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	f := hc.Val()
	if len(f) == 0 {
		return nil, model.ErrNotFound
	}
	refs, err := unpack(cc.Val())
	if err != nil {
		return nil, fmt.Errorf("backend %q: %s: %w", s.cfg.Name, chunks, err)
	}
	m := &model.Manifest{Head: headOf(ns, id, f), Refs: refs}
	if len(refs) != m.Chunks {
		return nil, fmt.Errorf("backend %q: %s holds %d chunks, the head says %d", s.cfg.Name, chunks, len(refs), m.Chunks)
	}
	return m, nil
}

func (s *store) Delete(ctx context.Context, ns, id string) (bool, error) {
	head, chunks, ids, err := s.keys(ns, id)
	if err != nil {
		return false, err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	n, err := delScript.Run(ctx, s.c, []string{head, chunks, ids}, id).Int()
	return n > 0, err
}

func (s *store) List(ctx context.Context, ns, after string, limit int) ([]model.Head, error) {
	_, _, ids, err := s.keys(ns, "x")
	if err != nil {
		return nil, err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	min := "-"
	if after != "" {
		min = "(" + after
	}
	members, err := s.c.ZRangeByLex(ctx, ids, &redis.ZRangeBy{Min: min, Max: "+", Count: int64(limit)}).Result()
	if err != nil {
		return nil, err
	}
	cmds := make([]*redis.MapStringStringCmd, len(members))
	_, err = s.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, id := range members {
			head, _, _, _ := s.keys(ns, id)
			cmds[i] = p.HGetAll(ctx, head)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []model.Head
	for i, c := range cmds {
		if f := c.Val(); len(f) > 0 {
			out = append(out, headOf(ns, members[i], f))
		}
	}
	return out, nil
}

func (s *store) Namespaces(ctx context.Context) ([]string, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	nss, err := s.c.SMembers(ctx, s.shared.Meta+":namespaces").Result()
	sort.Strings(nss)
	return nss, err
}

func (s *store) Refs(ctx context.Context, fn func(string) error) error {
	nss, err := s.c.SMembers(ctx, s.shared.Meta+":namespaces").Result()
	if err != nil {
		return err
	}
	for _, ns := range nss {
		l, err := s.layout(ns)
		if err != nil {
			return err
		}
		if err := s.scan(ctx, l.Chunks+tag(ns)+":*", func(key string) error {
			v, err := s.c.Get(ctx, key).Result()
			if errors.Is(err, redis.Nil) {
				return nil
			}
			if err != nil {
				return err
			}
			refs, err := unpack(v)
			if err != nil {
				return err
			}
			for _, r := range refs {
				if err := fn(r.Address); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// scan visits every key matching pattern, on every primary in cluster mode.
func (s *store) scan(ctx context.Context, pattern string, fn func(string) error) error {
	one := func(ctx context.Context, c redis.UniversalClient) error {
		it := c.Scan(ctx, 0, pattern, 500).Iterator()
		for it.Next(ctx) {
			if err := fn(it.Val()); err != nil {
				return err
			}
		}
		return it.Err()
	}
	if cc, ok := s.c.(*redis.ClusterClient); ok {
		return cc.ForEachMaster(ctx, func(ctx context.Context, c *redis.Client) error { return one(ctx, c) })
	}
	return one(ctx, s.c)
}

func (s *store) RegisterNode(ctx context.Context, n model.Node) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	b, _ := json.Marshal(n)
	return s.c.HSet(ctx, s.shared.Nodes, n.ID, string(b)).Err()
}

func (s *store) Nodes(ctx context.Context) ([]model.Node, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	m, err := s.c.HGetAll(ctx, s.shared.Nodes).Result()
	if err != nil {
		return nil, err
	}
	var out []model.Node
	for _, v := range m {
		var n model.Node
		if json.Unmarshal([]byte(v), &n) == nil {
			out = append(out, n)
		}
	}
	return out, nil
}
