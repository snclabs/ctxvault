// Package app assembles a running CtxVault server from a checked
// configuration: logger, chunk store, mapping databases, service, HTTP and
// HTTPS listeners, and the background jobs.
package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/snclabs/ctxvault/internal/access"
	"github.com/snclabs/ctxvault/internal/api"
	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/chunkstore"
	"github.com/snclabs/ctxvault/internal/config"
	"github.com/snclabs/ctxvault/internal/metrics"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/vault"
	"github.com/snclabs/ctxvault/internal/version"

	// Every mapping database family; each file carries its own build tag.
	_ "github.com/snclabs/ctxvault/internal/backend/cassstore"
	_ "github.com/snclabs/ctxvault/internal/backend/dynamostore"
	_ "github.com/snclabs/ctxvault/internal/backend/mongostore"
	_ "github.com/snclabs/ctxvault/internal/backend/redisstore"
	_ "github.com/snclabs/ctxvault/internal/backend/searchstore"
	_ "github.com/snclabs/ctxvault/internal/backend/sqlstore"
)

// KindOK reports whether a backend kind is compiled in.
func KindOK(kind string) bool {
	_, ok := backend.Canonical(kind)
	return ok
}

// Logger builds the logger the configuration asks for.
func Logger(c *config.Config) *slog.Logger {
	lv := slog.LevelInfo
	switch c.Log.Level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	}
	o := &slog.HandlerOptions{Level: lv}
	if c.Log.Format == "text" {
		return slog.New(slog.NewTextHandler(os.Stderr, o))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, o))
}

// BackendConfig converts one configured database.
func BackendConfig(b config.Backend) backend.Config {
	return backend.Config{
		Name: b.Name, Kind: b.Kind, DSN: b.ResolvedDSN, Prefix: b.Prefix, Template: b.Template, PerNamespace: b.PerNamespace,
		AutoCreate: b.AutoCreate == nil || *b.AutoCreate, Schema: b.Schema, Options: b.Options, Timeout: b.Timeout.D(),
		MaxOpen: b.MaxOpen, MaxIdle: b.MaxIdle, ConnLifetime: b.ConnLifetime.D(), DriverVersion: b.DriverVersion,
		TLS: backend.TLS{Enabled: b.TLS.Enabled, CAFile: b.TLS.CAFile, CertFile: b.TLS.CertFile, KeyFile: b.TLS.KeyFile,
			ServerName: b.TLS.ServerName, InsecureSkipVerify: b.TLS.InsecureSkipVerify},
	}
}

// OpenBackends creates and opens every configured database, retrying
// unreachable ones until wait has passed. On error, the ones already open
// are closed.
func OpenBackends(ctx context.Context, c *config.Config, log *slog.Logger, wait time.Duration) ([]vault.Named, error) {
	var out []vault.Named
	closeAll := func() {
		for _, b := range out {
			b.Close()
		}
	}
	for _, bc := range c.Mapping.Backends {
		cfg := BackendConfig(bc)
		cfg.TLS.CAFile, cfg.TLS.CertFile, cfg.TLS.KeyFile = c.Path(cfg.TLS.CAFile), c.Path(cfg.TLS.CertFile), c.Path(cfg.TLS.KeyFile)
		cfg.DSN = sqlitePath(c, cfg.Kind, cfg.DSN)
		b, err := backend.New(cfg)
		if err != nil {
			closeAll()
			return nil, err
		}
		deadline := time.Now().Add(wait)
		for attempt := 1; ; attempt++ {
			err = b.Open(ctx)
			if err == nil {
				break
			}
			// Objects that are not ours or a newer schema will not fix themselves.
			if errors.Is(err, backend.ErrForeignObject) || errors.Is(err, backend.ErrNewerSchema) || errors.Is(err, backend.ErrOlderSchema) || time.Now().After(deadline) || ctx.Err() != nil {
				b.Close()
				closeAll()
				return nil, err
			}
			log.Warn("mapping database not ready; retrying", "backend", bc.Name, "attempt", attempt, "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(min(time.Duration(attempt)*time.Second, 5*time.Second)):
			}
		}
		canon, _ := backend.Canonical(bc.Kind)
		log.Info("mapping database ready", "backend", bc.Name, "kind", canon, "layout", b.Layout())
		out = append(out, vault.Named{Name: bc.Name, Kind: canon, Backend: b})
	}
	return out, nil
}

// sqlitePath resolves a relative SQLite file against the configuration
// file's directory, like every other path in the configuration, so the
// mapping does not depend on the directory the server was started from.
func sqlitePath(c *config.Config, kind, dsn string) string {
	if canon, _ := backend.Canonical(kind); canon != "sqlite" {
		return dsn
	}
	return c.SQLitePath(dsn)
}

// certReloader serves the certificate files and picks up replaced files
// without a restart.
type certReloader struct {
	cert, key string
	mu        sync.Mutex
	cur       *tls.Certificate
	modCert   time.Time
	modKey    time.Time
	checked   time.Time
}

func (r *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil && time.Since(r.checked) < 30*time.Second {
		return r.cur, nil
	}
	r.checked = time.Now()
	sc, err1 := os.Stat(r.cert)
	sk, err2 := os.Stat(r.key)
	if err1 == nil && err2 == nil && r.cur != nil && sc.ModTime().Equal(r.modCert) && sk.ModTime().Equal(r.modKey) {
		return r.cur, nil
	}
	c, err := tls.LoadX509KeyPair(r.cert, r.key)
	if err != nil {
		if r.cur != nil {
			return r.cur, nil // keep serving the previous certificate
		}
		return nil, err
	}
	r.cur = &c
	if err1 == nil && err2 == nil {
		r.modCert, r.modKey = sc.ModTime(), sk.ModTime()
	}
	return r.cur, nil
}

// TLSConfig builds the server TLS configuration.
func TLSConfig(c *config.Config) (*tls.Config, error) {
	h := c.Server.HTTPS
	rl := &certReloader{cert: c.Path(h.CertFile), key: c.Path(h.KeyFile)}
	if _, err := rl.get(nil); err != nil {
		return nil, fmt.Errorf("server.https: %w", err)
	}
	t := &tls.Config{GetCertificate: rl.get, MinVersion: tls.VersionTLS12}
	if h.MinVersion == "1.3" {
		t.MinVersion = tls.VersionTLS13
	}
	if h.ClientCAFile != "" {
		pem, err := os.ReadFile(c.Path(h.ClientCAFile))
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("server.https.client_ca_file holds no PEM certificate")
		}
		t.ClientCAs = pool
		t.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return t, nil
}

func previousKeys(c *config.Config) [][]byte {
	var out [][]byte
	for _, k := range c.Storage.PreviousKeyValues {
		out = append(out, []byte(k))
	}
	return out
}

// OpenVault opens the chunk store and the mapping databases of a checked
// configuration without serving HTTP, for offline export and import. The
// returned function closes the databases.
func OpenVault(ctx context.Context, c *config.Config, log *slog.Logger) (*vault.Vault, func(), error) {
	store, err := chunkstore.Open(c.Path(c.Storage.DataDir), chunkstore.Options{MaxBytes: int64(c.Storage.MaxBytes), Compression: c.Storage.Compression, Sync: c.Storage.Sync, AddressKey: []byte(c.Storage.AddressKeyValue), PreviousKeys: previousKeys(c)})
	if err != nil {
		return nil, nil, err
	}
	nodeID, err := c.NodeID()
	if err != nil {
		return nil, nil, err
	}
	backends, err := OpenBackends(ctx, c, log, 0)
	if err != nil {
		return nil, nil, err
	}
	chunking, _ := c.ChunkOptions()
	v := vault.New(store, backends, vault.Options{Node: model.Node{ID: nodeID, URL: c.AdvertiseURL()}, Chunking: chunking,
		MaxChunks: c.Limits.MaxChunks, WritePolicy: c.Mapping.WritePolicy, PeerToken: c.Peers.Value, PeerTimeout: c.Peers.Timeout.D(),
		ReplicateOnRead: c.Peers.ReplicateOnRead, GCGrace: c.GC.Grace.D(), Logger: log,
		SentenceMarks: c.Chunking.SentenceMarks, MarkMinChars: c.Chunking.MarkMinChars, MaxMarks: c.Limits.MaxMarks})
	return v, func() {
		for _, b := range backends {
			b.Close()
		}
	}, nil
}

// Server is a running CtxVault.
type Server struct {
	Vault    *vault.Vault
	Handler  *api.Server
	backends []vault.Named
	http     []*http.Server
	lns      []net.Listener
	log      *slog.Logger
	cfg      *config.Config
	stop     context.CancelFunc
	wg       sync.WaitGroup
	// Addresses actually bound, for callers that asked for port 0.
	HTTPAddr, HTTPSAddr string
}

// Start builds and starts a server from a checked configuration.
func Start(ctx context.Context, c *config.Config, log *slog.Logger) (*Server, error) {
	reg := metrics.New()
	store, err := chunkstore.Open(c.Path(c.Storage.DataDir), chunkstore.Options{MaxBytes: int64(c.Storage.MaxBytes), Compression: c.Storage.Compression, Sync: c.Storage.Sync, AddressKey: []byte(c.Storage.AddressKeyValue), PreviousKeys: previousKeys(c)})
	if err != nil {
		return nil, err
	}
	nodeID, err := c.NodeID()
	if err != nil {
		return nil, fmt.Errorf("node id: %w", err)
	}
	backends, err := OpenBackends(ctx, c, log, c.Mapping.StartupWait.D())
	if err != nil {
		return nil, err
	}
	// The allow list: host names are resolved now and again at the
	// configured interval.
	acl, err := access.Parse(c.Server.Access.Allow, c.Server.Access.TrustedProxies, nil, log)
	if err != nil {
		for _, b := range backends {
			b.Close()
		}
		return nil, fmt.Errorf("server.access: %w", err)
	}
	acl.Refresh(ctx)
	// Bind the listeners first, so that the advertised URL carries the port
	// actually bound (port 0 picks a free one).
	var httpsLn, httpLn net.Listener
	closeLns := func() {
		for _, l := range []net.Listener{httpsLn, httpLn} {
			if l != nil {
				l.Close()
			}
		}
		for _, b := range backends {
			b.Close()
		}
	}
	var tc *tls.Config
	if l := c.Server.HTTPS.Listen; l != "" {
		if tc, err = TLSConfig(c); err != nil {
			closeLns()
			return nil, err
		}
		if httpsLn, err = net.Listen("tcp", l); err != nil {
			closeLns()
			return nil, fmt.Errorf("server.https.listen %s: %w", l, err)
		}
	}
	if l := c.Server.HTTP.Listen; l != "" {
		if httpLn, err = net.Listen("tcp", l); err != nil {
			closeLns()
			return nil, fmt.Errorf("server.http.listen %s: %w", l, err)
		}
	}
	advertise := c.AdvertiseURL()
	if c.Node.AdvertiseURL == "" {
		bound := httpLn
		if httpsLn != nil {
			bound = httpsLn
		}
		advertise = boundURL(c, bound, httpsLn != nil)
	}
	chunking, _ := c.ChunkOptions()
	v := vault.New(store, backends, vault.Options{
		Node: model.Node{ID: nodeID, URL: advertise}, Chunking: chunking,
		MaxContextBytes: int64(c.Limits.MaxBodyBytes), MaxChunks: c.Limits.MaxChunks, WritePolicy: c.Mapping.WritePolicy,
		PeerToken: c.Peers.Value, PeerTimeout: c.Peers.Timeout.D(), ReplicateOnRead: c.Peers.ReplicateOnRead,
		GCGrace: c.GC.Grace.D(), Logger: log, Metrics: reg,
		SentenceMarks: c.Chunking.SentenceMarks, MarkMinChars: c.Chunking.MarkMinChars, MaxMarks: c.Limits.MaxMarks,
		LookupCacheTTL: c.Lookup.CacheTTL.D(),
	})
	if c.Peers.CAFile != "" {
		pem, err := os.ReadFile(c.Path(c.Peers.CAFile))
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(pem)
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		v.SetPeerTLS(&http.Client{Transport: tr, Timeout: c.Peers.Timeout.D()})
	}
	var tokens []api.Token
	for _, t := range c.Auth.Tokens {
		tokens = append(tokens, api.Token{Name: t.Name, Role: t.Role, Value: t.Value})
	}
	h := api.New(v, api.Options{AuthRequired: c.Auth.Required, Tokens: tokens, MaxBodyBytes: int64(c.Limits.MaxBodyBytes),
		MaxConcurrent: c.Limits.MaxConcurrentRequests, MaxList: c.Limits.MaxList, AllowClientChunking: c.Chunking.AllowClientOverride,
		WritePolicy: c.Mapping.WritePolicy, Access: acl, HealthFromAnywhere: c.Server.Access.HealthFromAnywhere, Logger: log, Metrics: reg})

	bg, stop := context.WithCancel(context.Background())
	s := &Server{Vault: v, Handler: h, backends: backends, log: log, cfg: c, stop: stop}
	newSrv := func(handler http.Handler) *http.Server {
		return &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: c.Server.ReadTimeout.D(),
			WriteTimeout: c.Server.WriteTimeout.D(), IdleTimeout: c.Server.IdleTimeout.D(), MaxHeaderBytes: 1 << 20,
			ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	}
	// Without a proxy in front and without health checks from elsewhere,
	// refuse connections from other addresses before reading anything
	// (before the TLS handshake on HTTPS). The handler checks again.
	if !acl.Open() && !acl.HasProxies() && !c.Server.Access.HealthFromAnywhere {
		denied := func(a netip.Addr) {
			reg.Inc("ctxvault_access_denied_total", "Requests and connections refused by the allow list.", 1, "where", "connection")
			log.Warn("connection from an address that is not allowed", "client", a.String())
		}
		if httpsLn != nil {
			httpsLn = acl.Listener(httpsLn, denied)
		}
		if httpLn != nil {
			httpLn = acl.Listener(httpLn, denied)
		}
	}
	if httpsLn != nil {
		srv := newSrv(h)
		srv.TLSConfig = tc
		s.HTTPSAddr = httpsLn.Addr().String()
		s.serve(srv, tls.NewListener(httpsLn, tc))
	}
	if httpLn != nil {
		var handler http.Handler = h
		if c.Server.RedirectHTTPToHTTPS {
			handler = redirect(h, s.HTTPSAddr)
		}
		s.HTTPAddr = httpLn.Addr().String()
		s.serve(newSrv(handler), httpLn)
	}
	// Register this node now and keep the registration fresh.
	v.Register(ctx)
	s.every(bg, time.Minute, func(ctx context.Context) { v.Register(ctx) })
	if !acl.Open() {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			acl.Run(bg, c.Server.Access.Refresh.D())
		}()
		log.Info("access limited to allowed addresses", "entries", len(c.Server.Access.Allow), "hosts", acl.Hosts(),
			"trusted_proxies", len(c.Server.Access.TrustedProxies), "health_from_anywhere", c.Server.Access.HealthFromAnywhere)
	}
	if iv := c.GC.Interval.D(); iv > 0 {
		s.every(bg, iv, func(ctx context.Context) {
			rep, err := v.GC(ctx, false)
			if err != nil {
				log.Warn("scheduled garbage collection stopped", "error", err)
				return
			}
			log.Info("garbage collection", "removed", rep.Removed, "freed_bytes", rep.FreedBytes, "scanned", rep.Scanned, "took", rep.Took)
		})
	}
	log.Info("ctxvault started", "version", version.Version, "node", nodeID, "advertise_url", advertise,
		"http", s.HTTPAddr, "https", s.HTTPSAddr, "data_dir", store.Dir(), "chunks", store.Stats().Chunks, "keyed_addresses", store.Addresser().Keyed(), "write_policy", c.Mapping.WritePolicy)
	return s, nil
}

// boundURL is the URL of a bound listener: the configured host (or this
// machine's name for a wildcard host) and the bound port.
func boundURL(c *config.Config, ln net.Listener, https bool) string {
	listen := c.Server.HTTP.Listen
	scheme := "http"
	if https {
		listen, scheme = c.Server.HTTPS.Listen, "https"
	}
	host, _, _ := net.SplitHostPort(listen)
	if host == "" || host == "0.0.0.0" || host == "::" {
		host, _ = os.Hostname()
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return scheme + "://" + net.JoinHostPort(host, port)
}

// redirect sends plain HTTP requests to HTTPS, except health checks.
func redirect(h http.Handler, httpsAddr string) http.Handler {
	_, port, _ := net.SplitHostPort(httpsAddr)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			h.ServeHTTP(w, r)
			return
		}
		host := r.Host
		if hh, _, err := net.SplitHostPort(host); err == nil {
			host = hh
		}
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		http.Redirect(w, r, "https://"+host+":"+port+r.URL.RequestURI(), http.StatusPermanentRedirect)
	})
}

func (s *Server) serve(srv *http.Server, ln net.Listener) {
	s.http = append(s.http, srv)
	s.lns = append(s.lns, ln)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("listener stopped", "address", ln.Addr().String(), "error", err)
		}
	}()
}

func (s *Server) every(ctx context.Context, d time.Duration, f func(context.Context)) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				jctx, cancel := context.WithTimeout(ctx, d)
				f(jctx)
				cancel()
			}
		}
	}()
}

// Shutdown stops accepting requests, waits for those in progress, and
// closes the databases.
func (s *Server) Shutdown(ctx context.Context) error {
	if s.stop != nil {
		s.stop()
	}
	var first error
	for _, srv := range s.http {
		if err := srv.Shutdown(ctx); err != nil && first == nil {
			first = err
		}
	}
	s.wg.Wait()
	for _, b := range s.backends {
		b.Close()
	}
	return first
}
