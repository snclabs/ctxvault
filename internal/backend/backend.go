// Package backend defines what a mapping database does for CtxVault and
// keeps the registry of the kinds this build supports.
//
// A backend stores context heads and the ordered chunk addresses behind them,
// plus the node registry. It never stores chunk bytes. Each backend creates
// the tables, collections, indexes or keys it needs when they are missing,
// names them from the configured templates (package naming), and refuses to
// use objects that exist but were not created by CtxVault.
package backend

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/snclabs/ctxvault/internal/model"
)

// Config is one configured mapping database.
type Config struct {
	Name         string            `json:"name"`
	Kind         string            `json:"kind"`
	DSN          string            `json:"-"` // resolved from dsn, dsn_env or dsn_file
	Prefix       string            `json:"prefix"`
	Template     string            `json:"template"`
	PerNamespace bool              `json:"per_namespace"`
	AutoCreate   bool              `json:"auto_create"`
	Schema       string            `json:"schema"` // SQL schema, database, keyspace or index prefix, by kind
	Options      map[string]string `json:"options"`
	Timeout      time.Duration     `json:"-"`
	MaxOpen      int               `json:"max_open"`
	MaxIdle      int               `json:"max_idle"`
	ConnLifetime time.Duration     `json:"-"`
	TLS          TLS               `json:"tls"`
	// DriverVersion, when set, must equal the version of the driver module
	// compiled into this binary; the server refuses to start otherwise.
	DriverVersion string `json:"driver_version"`
}

// TLS settings for a database connection, where the kind supports them
// outside its own DSN.
type TLS struct {
	Enabled            bool   `json:"enabled"`
	CAFile             string `json:"ca_file"`
	CertFile           string `json:"cert_file"`
	KeyFile            string `json:"key_file"`
	ServerName         string `json:"server_name"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify"`
}

// Config builds a tls.Config, or nil when TLS is off.
func (t TLS) Config() (*tls.Config, error) {
	if !t.Enabled {
		return nil, nil
	}
	c := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: t.ServerName, InsecureSkipVerify: t.InsecureSkipVerify}
	if t.CAFile != "" {
		pem, err := os.ReadFile(t.CAFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s holds no PEM certificate", t.CAFile)
		}
		c.RootCAs = pool
	}
	if t.CertFile != "" || t.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
		if err != nil {
			return nil, err
		}
		c.Certificates = []tls.Certificate{cert}
	}
	return c, nil
}

// Backend is one mapping database.
type Backend interface {
	// Open connects and, with auto_create, creates the shared objects.
	Open(ctx context.Context) error
	// Ensure prepares the objects of one namespace (per-namespace layout).
	Ensure(ctx context.Context, ns string) error
	// Put stores m unless a version >= m.Version is stored (model.ErrStale).
	Put(ctx context.Context, m *model.Manifest) error
	// Get returns the stored manifest or model.ErrNotFound.
	Get(ctx context.Context, ns, id string) (*model.Manifest, error)
	// Delete removes a context; false when there was none.
	Delete(ctx context.Context, ns, id string) (bool, error)
	// List returns heads in id order after the given id.
	List(ctx context.Context, ns, after string, limit int) ([]model.Head, error)
	// Namespaces lists the namespaces that hold or held contexts.
	Namespaces(ctx context.Context) ([]string, error)
	// Refs calls fn for every chunk address referenced by any context.
	Refs(ctx context.Context, fn func(addr string) error) error
	// RegisterNode records a node and its URL; Nodes lists them.
	RegisterNode(ctx context.Context, n model.Node) error
	Nodes(ctx context.Context) ([]model.Node, error)
	Ping(ctx context.Context) error
	// Layout names the objects in use, for display.
	Layout() map[string]string
	Close() error
}

// Scanner is implemented by backends that can read every record of a
// namespace in one streaming pass (one query or a few pipelined batches),
// which makes a lookup over many contexts cheap. Backends without it are
// read with List and Get.
type Scanner interface {
	Scan(ctx context.Context, ns string, fn func(*model.Manifest) error) error
}

// Kind describes one supported database family.
type Kind struct {
	Name    string   // canonical kind, also the naming rule
	Aliases []string // other products that speak the same protocol
	Module  string   // Go module of the driver, or "" for the built-in client
	New     func(Config) (Backend, error)
}

var (
	regMu sync.Mutex
	kinds = map[string]*Kind{}
	alias = map[string]string{}
)

// Register adds a kind. Driver files call it from init, so a kind exists
// only when its driver is compiled in (see build tags in docs/drivers.md).
func Register(k *Kind) {
	regMu.Lock()
	defer regMu.Unlock()
	kinds[k.Name] = k
	alias[k.Name] = k.Name
	for _, a := range k.Aliases {
		alias[a] = k.Name
	}
}

// Canonical maps a configured kind or alias to its canonical kind.
func Canonical(kind string) (string, bool) {
	regMu.Lock()
	defer regMu.Unlock()
	k, ok := alias[strings.ToLower(strings.TrimSpace(kind))]
	return k, ok
}

// New creates the backend for a configuration.
func New(c Config) (Backend, error) {
	canon, ok := Canonical(c.Kind)
	if !ok {
		return nil, fmt.Errorf("backend %q: kind %q is not supported by this build (supported: %s)", c.Name, c.Kind, strings.Join(KindNames(), ", "))
	}
	regMu.Lock()
	k := kinds[canon]
	regMu.Unlock()
	if err := CheckDriverVersion(k, c.DriverVersion); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	}
	c.Kind = canon
	return k.New(c)
}

// KindNames lists canonical kinds and aliases, sorted.
func KindNames() []string {
	regMu.Lock()
	defer regMu.Unlock()
	var out []string
	for a := range alias {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// Driver is a compiled-in driver and its module version.
type Driver struct {
	Kind    string   `json:"kind"`
	Aliases []string `json:"aliases,omitempty"`
	Module  string   `json:"module"`
	Version string   `json:"version"`
}

// Drivers lists the drivers compiled into this binary.
func Drivers() []Driver {
	regMu.Lock()
	defer regMu.Unlock()
	var out []Driver
	for _, k := range kinds {
		d := Driver{Kind: k.Name, Aliases: append([]string(nil), k.Aliases...), Module: k.Module, Version: moduleVersion(k.Module)}
		if k.Module == "" {
			d.Module, d.Version = "built-in", "-"
		}
		sort.Strings(d.Aliases)
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}

func moduleVersion(mod string) string {
	if mod == "" {
		return "-"
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, d := range info.Deps {
		if d.Path == mod {
			if d.Replace != nil {
				if d.Replace.Version != "" {
					return d.Replace.Version
				}
				return d.Version + " (replaced by " + d.Replace.Path + ")"
			}
			return d.Version
		}
	}
	return "unknown"
}

// CheckDriverVersion fails when want is set and the compiled driver differs.
func CheckDriverVersion(k *Kind, want string) error {
	if want == "" {
		return nil
	}
	if k.Module == "" {
		return fmt.Errorf("driver_version is set but kind %q uses the built-in client", k.Name)
	}
	got := moduleVersion(k.Module)
	if strings.TrimPrefix(got, "v") != strings.TrimPrefix(want, "v") {
		return fmt.Errorf("driver_version %s is required but this binary has %s %s; rebuild with scripts/drivers.sh set %s %s", want, k.Module, got, k.Name, want)
	}
	return nil
}

// Errors common to backends.
var (
	ErrForeignObject = errors.New("exists but was not created by CtxVault")
	ErrNewerSchema   = errors.New("was written by a newer CtxVault schema")
	// ErrOlderSchema means the objects hold an earlier layout; move the data
	// with a bundle (docs/operations.md) or use another prefix.
	ErrOlderSchema = errors.New("holds an earlier CtxVault schema")
)

// Timeout returns a context bounded by the backend's operation timeout.
func Timeout(ctx context.Context, c Config) (context.Context, context.CancelFunc) {
	if c.Timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, c.Timeout)
}

// RedactDSN hides the password of a URL-style or key=value DSN for logs.
func RedactDSN(dsn string) string {
	if i := strings.Index(dsn, "://"); i >= 0 {
		rest := dsn[i+3:]
		if at := strings.LastIndex(rest, "@"); at >= 0 {
			cred := rest[:at]
			if c := strings.Index(cred, ":"); c >= 0 {
				return dsn[:i+3] + cred[:c] + ":***" + rest[at:]
			}
		}
		return dsn
	}
	// key=value forms and user:pass@tcp(...) forms.
	if at := strings.LastIndex(dsn, "@"); at >= 0 && strings.Contains(dsn[:at], ":") {
		c := strings.Index(dsn[:at], ":")
		return dsn[:c] + ":***" + dsn[at:]
	}
	fields := strings.Fields(dsn)
	for i, f := range fields {
		if strings.HasPrefix(strings.ToLower(f), "password=") {
			fields[i] = "password=***"
		}
	}
	return strings.Join(fields, " ")
}
