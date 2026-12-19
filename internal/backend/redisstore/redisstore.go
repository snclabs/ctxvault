//go:build !no_redis

// Package redisstore stores context mappings in Redis and the servers that
// speak its protocol (Valkey, KeyDB, Dragonfly), standalone, in cluster mode
// or behind Sentinel.
//
// Keys (names from the configured template; {ns} is a hash tag, so every key
// of one namespace lives in one cluster slot and a write can be atomic):
//
//	<contexts>:{ns}:<id>  hash    one record per context: head fields and
//	                              "map", the whole address list as one value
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
	"github.com/snclabs/ctxvault/internal/chunkmap"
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
  'ctype', ARGV[5], 'strategy', ARGV[6], 'node', ARGV[7], 'labels', ARGV[8], 'created', created, 'updated', ARGV[10],
  'map', ARGV[11])
redis.call('ZADD', KEYS[2], 0, ARGV[12])
return 1
`)

var delScript = redis.NewScript(`
local n = redis.call('DEL', KEYS[1])
redis.call('ZREM', KEYS[2], ARGV[1])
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

func (s *store) keys(ns, id string) (head, ids string, err error) {
	l, err := s.layout(ns)
	if err != nil {
		return
	}
	return l.Contexts + tag(ns) + ":" + id, l.Index + tag(ns), nil
}

func (s *store) Layout() map[string]string {
	l := s.shared
	if s.cfg.PerNamespace {
		l, _ = naming.For("redis", s.cfg.Template, s.cfg.Prefix, "<namespace>", true)
	}
	return map[string]string{
		"contexts": l.Contexts + ":{<namespace>}:<id>", "index": l.Index + ":{<namespace>}",
		"meta": s.shared.Meta, "nodes": s.shared.Nodes,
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
	} else if n < version.Schema {
		return fmt.Errorf("backend %q: key %s %w (%d; this build writes %d): export with the earlier release and import here, or use another prefix", s.cfg.Name, meta, backend.ErrOlderSchema, n, version.Schema)
	}
	return nil
}

func (s *store) Ensure(ctx context.Context, ns string) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.c.SAdd(ctx, s.shared.Meta+":namespaces", ns).Err()
}

func (s *store) Put(ctx context.Context, m *model.Manifest) error {
	head, ids, err := s.keys(m.Namespace, m.ID)
	if err != nil {
		return err
	}
	cmap, err := chunkmap.Text(m.Refs, m.Marks)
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
	n, err := putScript.Run(ctx, s.c, []string{head, ids},
		m.Version, m.Root, m.Bytes, len(m.Refs), m.ContentType, m.Strategy, m.Node, labels, m.CreatedMs, m.UpdatedMs, cmap, m.ID).Int()
	if err != nil {
		return err
	}
	if n == 0 {
		return model.ErrStale
	}
	return nil
}

var headFields = []string{"ver", "root", "bytes", "count", "ctype", "strategy", "node", "labels", "created", "updated"}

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
	head, _, err := s.keys(ns, id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	f, err := s.c.HGetAll(ctx, head).Result()
	if err != nil {
		return nil, err
	}
	if len(f) == 0 {
		return nil, model.ErrNotFound
	}
	h := headOf(ns, id, f)
	refs, marks, err := chunkmap.DecodeText(f["map"], h.Bytes)
	if err != nil {
		return nil, fmt.Errorf("backend %q: %s: %w", s.cfg.Name, head, err)
	}
	return &model.Manifest{Head: h, Refs: refs, Marks: marks}, nil
}

func (s *store) Delete(ctx context.Context, ns, id string) (bool, error) {
	head, ids, err := s.keys(ns, id)
	if err != nil {
		return false, err
	}
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	n, err := delScript.Run(ctx, s.c, []string{head, ids}, id).Int()
	return n > 0, err
}

// Scan reads every record of a namespace in pipelined batches.
func (s *store) Scan(ctx context.Context, ns string, fn func(*model.Manifest) error) error {
	_, ids, err := s.keys(ns, "x")
	if err != nil {
		return err
	}
	min := "-"
	for {
		members, err := s.c.ZRangeByLex(ctx, ids, &redis.ZRangeBy{Min: min, Max: "+", Count: 500}).Result()
		if err != nil {
			return err
		}
		cmds := make([]*redis.MapStringStringCmd, len(members))
		if _, err := s.c.Pipelined(ctx, func(p redis.Pipeliner) error {
			for i, id := range members {
				head, _, _ := s.keys(ns, id)
				cmds[i] = p.HGetAll(ctx, head)
			}
			return nil
		}); err != nil {
			return err
		}
		for i, c := range cmds {
			f := c.Val()
			if len(f) == 0 {
				continue // removed meanwhile
			}
			h := headOf(ns, members[i], f)
			refs, marks, err := chunkmap.DecodeText(f["map"], h.Bytes)
			if err != nil {
				return fmt.Errorf("backend %q: context %s/%s: %w", s.cfg.Name, ns, members[i], err)
			}
			if err := fn(&model.Manifest{Head: h, Refs: refs, Marks: marks}); err != nil {
				return err
			}
		}
		if len(members) < 500 {
			return nil
		}
		min = "(" + members[len(members)-1]
	}
}

func (s *store) List(ctx context.Context, ns, after string, limit int) ([]model.Head, error) {
	_, ids, err := s.keys(ns, "x")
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
	cmds := make([]*redis.SliceCmd, len(members))
	_, err = s.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, id := range members {
			head, _, _ := s.keys(ns, id)
			// The map can be large; listing needs only the head fields.
			cmds[i] = p.HMGet(ctx, head, headFields...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var out []model.Head
	for i, c := range cmds {
		vals := c.Val()
		f := map[string]string{}
		for k, v := range vals {
			if sv, ok := v.(string); ok {
				f[headFields[k]] = sv
			}
		}
		if f["ver"] != "" {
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
		if err := s.scan(ctx, l.Contexts+tag(ns)+":*", func(key string) error {
			v, err := s.c.HMGet(ctx, key, "bytes", "map").Result()
			if err != nil {
				return err
			}
			cm, _ := v[1].(string)
			if cm == "" {
				return nil // removed meanwhile
			}
			total, _ := strconv.ParseInt(fmt.Sprint(v[0]), 10, 64)
			refs, err := chunkmap.FromText(cm, total)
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
