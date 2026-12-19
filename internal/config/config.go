// Package config loads, overrides and checks the CtxVault configuration.
//
// The file is YAML. Any setting can be overridden by an environment variable
// named CTXVAULT_ followed by the path in upper case with "__" between
// levels, for example CTXVAULT_SERVER__HTTPS__LISTEN=":8443" or, for the
// first mapping database, CTXVAULT_MAPPING__BACKENDS__0__DSN.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/snclabs/ctxvault/internal/access"
	"github.com/snclabs/ctxvault/internal/chunker"
	"github.com/snclabs/ctxvault/internal/yamlite"
)

// Duration accepts "1h30m", "10s" or a number of seconds.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch x := v.(type) {
	case float64:
		*d = Duration(time.Duration(x * float64(time.Second)))
	case string:
		if x == "" || x == "0" {
			*d = 0
			return nil
		}
		p, err := time.ParseDuration(x)
		if err != nil {
			return fmt.Errorf("duration %q: use a form such as 500ms, 10s, 5m or 1h", x)
		}
		*d = Duration(p)
	case nil:
		*d = 0
	default:
		return fmt.Errorf("duration: unexpected %v", v)
	}
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// D returns the time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Size accepts "64MiB", "2GB", "512KiB" or a number of bytes.
type Size int64

func (s *Size) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch x := v.(type) {
	case float64:
		*s = Size(x)
	case string:
		n, err := ParseSize(x)
		if err != nil {
			return err
		}
		*s = Size(n)
	case nil:
		*s = 0
	default:
		return fmt.Errorf("size: unexpected %v", v)
	}
	return nil
}

// ParseSize parses a byte size with an optional unit.
func ParseSize(x string) (int64, error) {
	t := strings.TrimSpace(x)
	units := []struct {
		suf string
		mul int64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1}}
	for _, u := range units {
		if strings.HasSuffix(strings.ToUpper(t), strings.ToUpper(u.suf)) && (u.suf != "B" || len(t) > 1) {
			num := strings.TrimSpace(t[:len(t)-len(u.suf)])
			f, err := strconv.ParseFloat(num, 64)
			if err != nil || f < 0 {
				break
			}
			return int64(f * float64(u.mul)), nil
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("size %q: use bytes or a unit such as 512KiB, 64MiB, 10GiB", x)
	}
	return n, nil
}

// Config is the whole configuration.
type Config struct {
	ConfigVersion int      `json:"config_version"`
	Node          Node     `json:"node"`
	Server        Server   `json:"server"`
	Auth          Auth     `json:"auth"`
	Storage       Storage  `json:"storage"`
	Chunking      Chunking `json:"chunking"`
	Limits        Limits   `json:"limits"`
	Mapping       Mapping  `json:"mapping"`
	Lookup        Lookup   `json:"lookup"`
	Peers         Peers    `json:"peers"`
	GC            GC       `json:"gc"`
	Log           Log      `json:"log"`

	// Where the file was read from; relative paths resolve against its directory.
	Dir string `json:"-"`
}

type Node struct {
	ID           string `json:"id"`
	AdvertiseURL string `json:"advertise_url"`
}

type Listener struct {
	Listen string `json:"listen"`
}

type HTTPS struct {
	Listen       string `json:"listen"`
	CertFile     string `json:"cert_file"`
	KeyFile      string `json:"key_file"`
	ClientCAFile string `json:"client_ca_file"`
	MinVersion   string `json:"min_version"`
}

// Access limits which client addresses may reach the server.
type Access struct {
	Allow              []string `json:"allow"`           // IPs, CIDR ranges, host names; empty = any address
	TrustedProxies     []string `json:"trusted_proxies"` // proxies whose X-Forwarded-For is believed
	Refresh            Duration `json:"refresh"`         // how often host names are resolved again
	HealthFromAnywhere bool     `json:"health_from_anywhere"`
}

type Server struct {
	Access              Access   `json:"access"`
	HTTP                Listener `json:"http"`
	HTTPS               HTTPS    `json:"https"`
	RedirectHTTPToHTTPS bool     `json:"redirect_http_to_https"`
	ReadTimeout         Duration `json:"read_timeout"`
	WriteTimeout        Duration `json:"write_timeout"`
	IdleTimeout         Duration `json:"idle_timeout"`
	ShutdownTimeout     Duration `json:"shutdown_timeout"`
}

type Token struct {
	Name      string `json:"name"`
	Role      string `json:"role"` // read, write, admin
	Token     string `json:"token"`
	TokenEnv  string `json:"token_env"`
	TokenFile string `json:"token_file"`
	Value     string `json:"-"`
}

type Auth struct {
	Required bool    `json:"required"`
	Tokens   []Token `json:"tokens"`
}

type Storage struct {
	DataDir     string `json:"data_dir"`
	MaxBytes    Size   `json:"max_bytes"`
	Compression string `json:"compression"`
	Sync        bool   `json:"sync"`
	// AddressKey makes chunk addresses keyed (HMAC-SHA256): an address seen
	// in a mapping database cannot be reproduced, or a guessed paragraph
	// confirmed, without the key. Every node sharing contexts needs the same key.
	AddressKey      string `json:"address_key"`
	AddressKeyEnv   string `json:"address_key_env"`
	AddressKeyFile  string `json:"address_key_file"`
	AddressKeyValue string `json:"-"`
	// Earlier address keys: chunks addressed with them stay readable, so
	// the key can be changed and `ctxvault readdress` can move the data.
	PreviousAddressKeys     []string `json:"previous_address_keys"`
	PreviousAddressKeyFiles []string `json:"previous_address_key_files"`
	PreviousKeyValues       []string `json:"-"`
}

type Chunking struct {
	Strategy            string `json:"strategy"`
	Min                 Size   `json:"min"`
	Target              Size   `json:"target"`
	Max                 Size   `json:"max"`
	AllowClientOverride bool   `json:"allow_client_override"`
	// SentenceMarks stores a fingerprint per sentence with each text
	// context, so contexts that share a sentence are related.
	SentenceMarks bool `json:"sentence_marks"`
	MarkMinChars  int  `json:"mark_min_chars"`
}

// Lookup tunes lookups of related contexts.
type Lookup struct {
	// CacheTTL keeps the address maps read for lookups in memory this long
	// (0 = off: every lookup reads the mapping database).
	CacheTTL Duration `json:"cache_ttl"`
}

type Limits struct {
	MaxBodyBytes          Size `json:"max_body_bytes"`
	MaxChunks             int  `json:"max_chunks"`
	MaxConcurrentRequests int  `json:"max_concurrent_requests"`
	MaxList               int  `json:"max_list"`
	MaxMarks              int  `json:"max_marks"`
}

type TLS struct {
	Enabled            bool   `json:"enabled"`
	CAFile             string `json:"ca_file"`
	CertFile           string `json:"cert_file"`
	KeyFile            string `json:"key_file"`
	ServerName         string `json:"server_name"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify"`
}

type Backend struct {
	Name          string            `json:"name"`
	Kind          string            `json:"kind"`
	DSN           string            `json:"dsn"`
	DSNEnv        string            `json:"dsn_env"`
	DSNFile       string            `json:"dsn_file"`
	Prefix        string            `json:"prefix"`
	Template      string            `json:"template"`
	PerNamespace  bool              `json:"per_namespace"`
	AutoCreate    *bool             `json:"auto_create"`
	Schema        string            `json:"schema"`
	Options       map[string]string `json:"options"`
	Timeout       Duration          `json:"timeout"`
	MaxOpen       int               `json:"max_open"`
	MaxIdle       int               `json:"max_idle"`
	ConnLifetime  Duration          `json:"conn_lifetime"`
	TLS           TLS               `json:"tls"`
	DriverVersion string            `json:"driver_version"`

	ResolvedDSN string `json:"-"`
}

type Mapping struct {
	WritePolicy string    `json:"write_policy"`
	StartupWait Duration  `json:"startup_wait"` // keep retrying unreachable databases this long at start
	Backends    []Backend `json:"backends"`
}

type Peers struct {
	Token           string   `json:"token"`
	TokenEnv        string   `json:"token_env"`
	TokenFile       string   `json:"token_file"`
	CAFile          string   `json:"ca_file"`
	Timeout         Duration `json:"timeout"`
	ReplicateOnRead bool     `json:"replicate_on_read"`
	Value           string   `json:"-"`
}

type GC struct {
	Interval Duration `json:"interval"`
	Grace    Duration `json:"grace"`
}

type Log struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

// Default returns the built-in defaults.
func Default() *Config {
	return &Config{
		ConfigVersion: 1,
		Server: Server{
			Access:       Access{Refresh: Duration(time.Minute), HealthFromAnywhere: true},
			HTTP:         Listener{Listen: "127.0.0.1:8080"},
			HTTPS:        HTTPS{MinVersion: "1.2"},
			ReadTimeout:  Duration(60 * time.Second),
			WriteTimeout: Duration(120 * time.Second), IdleTimeout: Duration(120 * time.Second),
			ShutdownTimeout: Duration(30 * time.Second),
		},
		Auth:     Auth{Required: true},
		Storage:  Storage{DataDir: "data", Compression: "auto", Sync: true},
		Chunking: Chunking{Strategy: "auto", AllowClientOverride: true, SentenceMarks: true, MarkMinChars: 12},
		Limits:   Limits{MaxBodyBytes: 64 << 20, MaxChunks: 50000, MaxConcurrentRequests: 256, MaxList: 1000, MaxMarks: 20000},
		Mapping:  Mapping{WritePolicy: "all", StartupWait: Duration(60 * time.Second)},
		Peers:    Peers{Timeout: Duration(30 * time.Second), ReplicateOnRead: true},
		GC:       GC{Grace: Duration(time.Hour)},
		Log:      Log{Level: "info", Format: "json"},
	}
}

// Load reads a file (if path is not empty), applies environment overrides
// and resolves secrets and relative paths. It does not validate; call Check.
func Load(path string, environ []string) (*Config, error) {
	tree := map[string]any{}
	dir := "."
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		v, err := yamlite.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", path, err)
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: the top level must be a map", path)
		}
		tree = m
		if abs, err := filepath.Abs(filepath.Dir(path)); err == nil {
			dir = abs
		}
	}
	if err := applyEnv(tree, environ); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(tree)
	if err != nil {
		return nil, err
	}
	c := Default()
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("configuration: %v", err)
	}
	c.Dir = dir
	return c, nil
}

// applyEnv sets CTXVAULT_A__B__C=value into the tree.
func applyEnv(tree map[string]any, environ []string) error {
	keys := []string{}
	vals := map[string]string{}
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(k, "CTXVAULT_") || !strings.Contains(k, "__") && k != "CTXVAULT_CONFIG_VERSION" {
			continue
		}
		keys = append(keys, k)
		vals[k] = v
	}
	sort.Strings(keys)
	for _, k := range keys {
		path := strings.Split(strings.ToLower(strings.TrimPrefix(k, "CTXVAULT_")), "__")
		if err := setPath(tree, path, scalar(vals[k])); err != nil {
			return fmt.Errorf("%s: %v", k, err)
		}
	}
	return nil
}

func scalar(s string) any {
	switch s {
	case "true":
		return true
	case "false":
		return false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	return s
}

func setPath(node map[string]any, path []string, v any) error {
	key := path[0]
	if len(path) == 1 {
		node[key] = v
		return nil
	}
	next := path[1]
	if idx, err := strconv.Atoi(next); err == nil {
		list, _ := node[key].([]any)
		for len(list) <= idx {
			list = append(list, map[string]any{})
		}
		node[key] = list
		if len(path) == 2 {
			list[idx] = v
			return nil
		}
		m, ok := list[idx].(map[string]any)
		if !ok {
			m = map[string]any{}
			list[idx] = m
		}
		return setPath(m, path[2:], v)
	}
	m, ok := node[key].(map[string]any)
	if !ok {
		m = map[string]any{}
		node[key] = m
	}
	return setPath(m, path[1:], v)
}

// Path resolves a path relative to the configuration file.
func (c *Config) Path(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.Dir, p)
}

func secret(c *Config, inline, env, file, what string) (string, error) {
	n := 0
	for _, s := range []string{inline, env, file} {
		if s != "" {
			n++
		}
	}
	if n > 1 {
		return "", fmt.Errorf("%s: set only one of the value, *_env and *_file", what)
	}
	switch {
	case env != "":
		v := os.Getenv(env)
		if v == "" {
			return "", fmt.Errorf("%s: environment variable %s is empty or not set", what, env)
		}
		return v, nil
	case file != "":
		b, err := os.ReadFile(c.Path(file))
		if err != nil {
			return "", fmt.Errorf("%s: %v", what, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return inline, nil
}

// Finding is one problem found by Check.
type Finding struct {
	Path string `json:"path"`
	Msg  string `json:"message"`
}

func (f Finding) String() string { return f.Path + ": " + f.Msg }

// Check validates the configuration, resolves secrets and returns every
// problem found. kindOK reports whether a backend kind is compiled in.
func (c *Config) Check(kindOK func(string) bool) []Finding {
	var fs []Finding
	add := func(path, format string, a ...any) { fs = append(fs, Finding{path, fmt.Sprintf(format, a...)}) }
	if c.ConfigVersion != 1 {
		add("config_version", "must be 1 (this build reads configuration version 1)")
	}
	if c.Server.HTTP.Listen == "" && c.Server.HTTPS.Listen == "" {
		add("server", "set server.http.listen, server.https.listen or both")
	}
	for path, l := range map[string]string{"server.http.listen": c.Server.HTTP.Listen, "server.https.listen": c.Server.HTTPS.Listen} {
		if l != "" {
			if _, _, err := net.SplitHostPort(l); err != nil {
				add(path, "%q is not host:port (use :8080 for every interface)", l)
			}
		}
	}
	if c.Server.HTTPS.Listen != "" {
		if c.Server.HTTPS.CertFile == "" || c.Server.HTTPS.KeyFile == "" {
			add("server.https", "cert_file and key_file are required when https.listen is set")
		}
		for _, f := range []string{c.Server.HTTPS.CertFile, c.Server.HTTPS.KeyFile, c.Server.HTTPS.ClientCAFile} {
			if f != "" {
				if _, err := os.Stat(c.Path(f)); err != nil {
					add("server.https", "%v", err)
				}
			}
		}
		if v := c.Server.HTTPS.MinVersion; v != "1.2" && v != "1.3" {
			add("server.https.min_version", "use 1.2 or 1.3")
		}
	}
	if _, err := access.Parse(c.Server.Access.Allow, c.Server.Access.TrustedProxies, nil, nil); err != nil {
		add("server.access", "%v", err)
	}
	if len(c.Server.Access.Allow) > 0 && c.Server.Access.Refresh < Duration(time.Second) {
		add("server.access.refresh", "use at least 1s")
	}
	if c.Server.RedirectHTTPToHTTPS && (c.Server.HTTPS.Listen == "" || c.Server.HTTP.Listen == "") {
		add("server.redirect_http_to_https", "needs both http.listen and https.listen")
	}
	roles := map[string]bool{"read": true, "write": true, "admin": true}
	names := map[string]bool{}
	for i := range c.Auth.Tokens {
		t := &c.Auth.Tokens[i]
		p := fmt.Sprintf("auth.tokens[%d]", i)
		if t.Name == "" || names[t.Name] {
			add(p+".name", "each token needs a unique name")
		}
		names[t.Name] = true
		if !roles[t.Role] {
			add(p+".role", "use read, write or admin")
		}
		v, err := secret(c, t.Token, t.TokenEnv, t.TokenFile, p)
		if err != nil {
			add(p, "%v", err)
		} else if len(v) < 16 {
			add(p, "the token must be at least 16 characters")
		}
		t.Value = v
	}
	if c.Auth.Required && len(c.Auth.Tokens) == 0 {
		add("auth", "auth.required is true but no token is configured; create one with `ctxvault token` or set auth.required: false for a closed test setup")
	}
	if c.Storage.DataDir == "" {
		add("storage.data_dir", "is required")
	}
	if v, err := secret(c, c.Storage.AddressKey, c.Storage.AddressKeyEnv, c.Storage.AddressKeyFile, "storage.address_key"); err != nil {
		add("storage", "%v", err)
	} else if v != "" && len(v) < 32 {
		add("storage.address_key", "use at least 32 characters (`ctxvault token` makes a suitable one)")
	} else {
		c.Storage.AddressKeyValue = v
	}
	c.Storage.PreviousKeyValues = nil
	for _, k := range c.Storage.PreviousAddressKeys {
		if k != "" {
			c.Storage.PreviousKeyValues = append(c.Storage.PreviousKeyValues, k)
		}
	}
	for _, f := range c.Storage.PreviousAddressKeyFiles {
		b, err := os.ReadFile(c.Path(f))
		if err != nil {
			add("storage.previous_address_key_files", "%v", err)
			continue
		}
		c.Storage.PreviousKeyValues = append(c.Storage.PreviousKeyValues, strings.TrimSpace(string(b)))
	}
	if c.Chunking.MarkMinChars < 1 {
		add("chunking.mark_min_chars", "must be at least 1")
	}
	if c.Limits.MaxMarks < 0 {
		add("limits.max_marks", "must not be negative (0 = no limit)")
	}
	if c.Lookup.CacheTTL < 0 {
		add("lookup.cache_ttl", "must not be negative")
	}
	switch c.Storage.Compression {
	case "auto", "none", "deflate":
	default:
		add("storage.compression", "use auto, none or deflate")
	}
	if _, err := c.ChunkOptions(); err != nil {
		add("chunking", "%v", err)
	}
	if c.Limits.MaxBodyBytes <= 0 {
		add("limits.max_body_bytes", "must be positive")
	}
	if c.Limits.MaxChunks <= 0 {
		add("limits.max_chunks", "must be positive")
	}
	if c.Limits.MaxConcurrentRequests <= 0 {
		add("limits.max_concurrent_requests", "must be positive")
	}
	if c.Limits.MaxList <= 0 {
		add("limits.max_list", "must be positive")
	}
	switch c.Mapping.WritePolicy {
	case "all", "primary", "any":
	default:
		add("mapping.write_policy", "use all, primary or any")
	}
	if len(c.Mapping.Backends) == 0 {
		add("mapping.backends", "configure at least one mapping database")
	}
	bnames := map[string]bool{}
	for i := range c.Mapping.Backends {
		b := &c.Mapping.Backends[i]
		p := fmt.Sprintf("mapping.backends[%d]", i)
		if b.Name == "" {
			b.Name = fmt.Sprintf("%s%d", b.Kind, i)
		}
		if bnames[b.Name] {
			add(p+".name", "%q is used twice", b.Name)
		}
		bnames[b.Name] = true
		if b.Kind == "" {
			add(p+".kind", "is required")
		} else if kindOK != nil && !kindOK(b.Kind) {
			add(p+".kind", "%q is not supported by this build (see `ctxvault drivers`)", b.Kind)
		}
		v, err := secret(c, b.DSN, b.DSNEnv, b.DSNFile, p+".dsn")
		if err != nil {
			add(p, "%v", err)
		} else if v == "" {
			add(p+".dsn", "set dsn, dsn_env or dsn_file")
		}
		b.ResolvedDSN = v
		if b.Prefix == "" {
			b.Prefix = "ctxvault"
		}
		if b.Timeout == 0 {
			b.Timeout = Duration(10 * time.Second)
		}
		if b.AutoCreate == nil {
			t := true
			b.AutoCreate = &t
		}
		// The chunk store holds chunks under their addresses and nothing
		// else; the combined address maps live in the mapping database,
		// which therefore may not be a file inside it.
		if k := strings.ToLower(b.Kind); (k == "sqlite" || k == "sqlite3") && v != "" {
			file, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(c.SQLitePath(v), "sqlite://"), "file:"), "?")
			if file != ":memory:" && c.Storage.DataDir != "" && within(file, c.Path(c.Storage.DataDir)) {
				add(p+".dsn", "the SQLite file %s is inside storage.data_dir; the chunk store holds only chunks under their addresses, so put the mapping database elsewhere (for example mapping/mapping.db)", file)
			}
		}
		if b.PerNamespace && b.Template != "" && !strings.Contains(b.Template, "{namespace}") {
			add(p+".template", "must contain {namespace} when per_namespace is true")
		}
		if b.Template != "" && !strings.Contains(b.Template, "{object}") {
			add(p+".template", "must contain {object}")
		}
	}
	if c.Peers.Timeout <= 0 {
		add("peers.timeout", "must be positive")
	}
	if v, err := secret(c, c.Peers.Token, c.Peers.TokenEnv, c.Peers.TokenFile, "peers.token"); err != nil {
		add("peers", "%v", err)
	} else {
		c.Peers.Value = v
	}
	if c.GC.Grace < Duration(time.Minute) {
		add("gc.grace", "use at least 1m, so that chunks of a write still in progress are never removed")
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		add("log.level", "use debug, info, warn or error")
	}
	switch c.Log.Format {
	case "json", "text":
	default:
		add("log.format", "use json or text")
	}
	return fs
}

// SQLitePath resolves the file of a SQLite DSN against the configuration's
// directory and returns the DSN with that path (query kept).
func (c *Config) SQLitePath(dsn string) string {
	rest := strings.TrimPrefix(strings.TrimPrefix(dsn, "sqlite://"), "file:")
	path, query, _ := strings.Cut(rest, "?")
	if path == "" || path == ":memory:" || filepath.IsAbs(path) {
		return dsn
	}
	out := c.Path(path)
	if query != "" {
		out += "?" + query
	}
	return out
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	p, err1 := filepath.Abs(path)
	d, err2 := filepath.Abs(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(d, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ChunkOptions returns the configured default chunking.
func (c *Config) ChunkOptions() (chunker.Options, error) {
	o := chunker.Options{Strategy: c.Chunking.Strategy, Min: int(c.Chunking.Min), Target: int(c.Chunking.Target), Max: int(c.Chunking.Max)}
	if o.Strategy == chunker.Auto {
		// Sizes given with auto apply to whichever strategy is chosen.
		probe := o
		probe.Strategy = chunker.Text
		_, err := probe.Normalize()
		return o, err
	}
	return o.Normalize()
}

// NodeID returns the configured node id or the one kept in the data
// directory, creating it on first start. The same id across restarts keeps
// the chunk locations recorded in the mapping databases valid.
func (c *Config) NodeID() (string, error) {
	if c.Node.ID != "" {
		return c.Node.ID, nil
	}
	dir := c.Path(c.Storage.DataDir)
	p := filepath.Join(dir, "node.id")
	if b, err := os.ReadFile(p); err == nil {
		id := strings.TrimSpace(string(b))
		if id != "" {
			return id, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	host, _ := os.Hostname()
	host = strings.ToLower(strings.Split(host, ".")[0])
	if host == "" {
		host = "node"
	}
	var r [4]byte
	rand.Read(r[:])
	id := host + "-" + hex.EncodeToString(r[:])
	if len(id) > 64 {
		id = id[len(id)-64:]
	}
	if err := os.WriteFile(p, []byte(id+"\n"), 0o640); err != nil {
		return "", err
	}
	return id, nil
}

// AdvertiseURL returns the URL other nodes use to reach this node.
func (c *Config) AdvertiseURL() string {
	if c.Node.AdvertiseURL != "" {
		return strings.TrimSuffix(c.Node.AdvertiseURL, "/")
	}
	scheme, listen := "http", c.Server.HTTP.Listen
	if c.Server.HTTPS.Listen != "" {
		scheme, listen = "https", c.Server.HTTPS.Listen
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host, _ = os.Hostname()
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}
