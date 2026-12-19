package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/snclabs/ctxvault/internal/config"
	"github.com/snclabs/ctxvault/internal/model"
)

const (
	adminTok = "admin-token-0123456789"
	writeTok = "write-token-0123456789"
	readTok  = "read--token-0123456789"
)

type node struct {
	t    *testing.T
	cfg  *config.Config
	srv  *Server
	base string
	tls  *http.Client
}

// newConfig builds a configuration for a node with its own data directory
// sharing the mapping database file.
func newConfig(t *testing.T, dataDir, mapping string) *config.Config {
	c := config.Default()
	c.Dir = t.TempDir()
	c.Server.HTTP.Listen = "127.0.0.1:0"
	c.Storage.DataDir = dataDir
	c.Storage.Sync = false
	c.Auth.Tokens = []config.Token{
		{Name: "admin", Role: "admin", Token: adminTok}, {Name: "app", Role: "write", Token: writeTok}, {Name: "peer", Role: "read", Token: readTok},
	}
	c.Peers.Token = readTok
	c.Mapping.Backends = []config.Backend{{Name: "main", Kind: "sqlite", DSN: mapping}}
	c.Mapping.StartupWait = 0
	c.GC.Grace = config.Duration(time.Minute)
	if fs := c.Check(KindOK); len(fs) > 0 {
		t.Fatalf("config: %v", fs)
	}
	return c
}

func start(t *testing.T, c *config.Config) *node {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := Start(context.Background(), c, log)
	if err != nil {
		t.Fatal(err)
	}
	n := &node{t: t, cfg: c, srv: s, base: "http://" + s.HTTPAddr}
	// Other nodes must reach this one: advertise the bound address.
	s.Vault.Node()
	return n
}

func (n *node) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n.srv.Shutdown(ctx)
}

func (n *node) req(method, path, token string, body []byte, hdr ...string) (*http.Response, []byte) {
	n.t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, n.base+path, r)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	c := http.DefaultClient
	if n.tls != nil {
		c = n.tls
	}
	resp, err := c.Do(req)
	if err != nil {
		n.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

type putReply struct {
	Manifest  model.Manifest    `json:"manifest"`
	NewChunks int               `json:"new_chunks"`
	Backends  map[string]string `json:"backends"`
}

func doc(n int) []byte {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "Paragraph %d. 컨텍스트 조각은 주소로 저장된다. The address maps to a local chunk.\n\n", i)
	}
	return []byte(b.String())
}

func TestStoreReadRestartAndPeers(t *testing.T) {
	mapping := filepath.Join(t.TempDir(), "mapping.db")
	dirA := filepath.Join(t.TempDir(), "a")
	a := start(t, newConfig(t, dirA, mapping))

	body := doc(60_000)
	// Authorization: no token, read-only token.
	if resp, _ := a.req("PUT", "/v1/contexts/demo/doc-1", "", body); resp.StatusCode != 401 {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	if resp, _ := a.req("PUT", "/v1/contexts/demo/doc-1", readTok, body); resp.StatusCode != 403 {
		t.Fatalf("read token writing: %d", resp.StatusCode)
	}
	resp, data := a.req("PUT", "/v1/contexts/demo/doc-1?label=lang=ko", writeTok, body, "Content-Type", "text/plain; charset=utf-8")
	if resp.StatusCode != 201 {
		t.Fatalf("put: %d %s", resp.StatusCode, data)
	}
	var put putReply
	json.Unmarshal(data, &put)
	m := put.Manifest
	if m.Strategy != "paragraph" || len(m.Refs) < 5 || put.Backends["main"] != "ok" || m.Labels["lang"] != "ko" {
		t.Fatalf("put reply: strategy %s refs %d backends %v", m.Strategy, len(m.Refs), put.Backends)
	}

	// Read back: whole, ranged, conditional.
	resp, got := a.req("GET", "/v1/contexts/demo/doc-1", readTok, nil)
	if resp.StatusCode != 200 || !bytes.Equal(got, body) || resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("get: %d equal=%v type %q", resp.StatusCode, bytes.Equal(got, body), resp.Header.Get("Content-Type"))
	}
	resp, got = a.req("GET", "/v1/contexts/demo/doc-1", readTok, nil, "Range", "bytes=10000-10999")
	if resp.StatusCode != 206 || !bytes.Equal(got, body[10000:11000]) {
		t.Fatalf("range: %d %d bytes", resp.StatusCode, len(got))
	}
	if resp, _ := a.req("GET", "/v1/contexts/demo/doc-1", readTok, nil, "If-None-Match", `"`+m.Root+`"`); resp.StatusCode != 304 {
		t.Fatalf("if-none-match: %d", resp.StatusCode)
	}
	// Storing the same bytes again adds no chunk.
	_, data = a.req("PUT", "/v1/contexts/demo/doc-copy", writeTok, body)
	json.Unmarshal(data, &put)
	if put.NewChunks != 0 || put.Manifest.Root != m.Root {
		t.Fatalf("dedup: %d new chunks, root %s vs %s", put.NewChunks, put.Manifest.Root, m.Root)
	}
	// A generated id.
	resp, data = a.req("POST", "/v1/contexts/demo", writeTok, []byte("short context"))
	json.Unmarshal(data, &put)
	if resp.StatusCode != 201 || len(put.Manifest.ID) != 26 {
		t.Fatalf("post: %d %s", resp.StatusCode, data)
	}
	resp, data = a.req("GET", "/v1/contexts/demo?limit=2", readTok, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(data), `"next"`) {
		t.Fatalf("list: %d %s", resp.StatusCode, data)
	}

	// Restart node A on the same data directory: same node id, same chunks,
	// same addresses, same bytes.
	idBefore := a.srv.Vault.Node().ID
	chunksBefore := a.srv.Vault.Store().Stats().Chunks
	a.stop()
	a = start(t, newConfig(t, dirA, mapping))
	if a.srv.Vault.Node().ID != idBefore {
		t.Fatalf("node id changed across a restart: %s -> %s", idBefore, a.srv.Vault.Node().ID)
	}
	if got := a.srv.Vault.Store().Stats().Chunks; got != chunksBefore {
		t.Fatalf("chunks after restart: %d, before %d", got, chunksBefore)
	}
	resp, data = a.req("GET", "/v1/contexts/demo/doc-1/manifest", readTok, nil)
	var after model.Manifest
	json.Unmarshal(data, &after)
	if resp.StatusCode != 200 || after.Root != m.Root || after.Refs[3] != m.Refs[3] {
		t.Fatalf("manifest after restart: %d root %s", resp.StatusCode, after.Root)
	}
	if _, got := a.req("GET", "/v1/contexts/demo/doc-1", readTok, nil); !bytes.Equal(got, body) {
		t.Fatal("bytes differ after a restart")
	}
	// The restarted node advertises its new port.
	a.srv.Vault.Register(context.Background())

	// Node B shares the mapping database but has its own, empty chunk store.
	// It fetches the chunks from A, checks them, and keeps copies.
	b := start(t, newConfig(t, filepath.Join(t.TempDir(), "b"), mapping))
	registerAt(t, a)
	resp, got = b.req("GET", "/v1/contexts/demo/doc-1", readTok, nil)
	if resp.StatusCode != 200 || !bytes.Equal(got, body) {
		t.Fatalf("read through node B: %d %d bytes", resp.StatusCode, len(got))
	}
	distinct := map[string]bool{}
	for _, r := range m.Refs {
		distinct[r.Address] = true
	}
	if b.srv.Vault.Store().Stats().Chunks < int64(len(distinct)) {
		t.Fatalf("node B kept %d chunks, expected %d", b.srv.Vault.Store().Stats().Chunks, len(distinct))
	}
	// With A gone, B still answers from its copies.
	a.stop()
	if _, got := b.req("GET", "/v1/contexts/demo/doc-1", readTok, nil); !bytes.Equal(got, body) {
		t.Fatal("node B could not serve its replicated copies")
	}

	// Delete and garbage-collect on B (grace 0 for the test).
	if resp, _ := b.req("DELETE", "/v1/contexts/demo/doc-1", writeTok, nil); resp.StatusCode != 200 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	if resp, _ := b.req("GET", "/v1/contexts/demo/doc-1", readTok, nil); resp.StatusCode != 404 {
		t.Fatalf("after delete: %d", resp.StatusCode)
	}
	// doc-copy still uses the same chunks, so nothing may be removed.
	rep, err := b.srv.Vault.GC(context.Background(), false)
	if err != nil || rep.Removed != 0 {
		t.Fatalf("gc removed chunks still referenced by doc-copy: %+v %v", rep, err)
	}
	b.req("DELETE", "/v1/contexts/demo/doc-copy", writeTok, nil)
	if resp, _ := b.req("POST", "/v1/admin/gc?dry_run=true", writeTok, nil); resp.StatusCode != 403 {
		t.Fatalf("gc with a write token: %d", resp.StatusCode)
	}
	resp, data = b.req("POST", "/v1/admin/gc?dry_run=true", adminTok, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(data), `"kept_recent"`) {
		t.Fatalf("gc dry run: %d %s", resp.StatusCode, data)
	}
	b.stop()
}

// registerAt records node A's current address (tests bind port 0).
func registerAt(t *testing.T, n *node) {
	t.Helper()
	v := n.srv.Vault
	node := v.Node()
	node.URL = n.base
	node.UpdatedMs = time.Now().UnixMilli()
	for _, b := range v.Backends() {
		if err := b.RegisterNode(context.Background(), node); err != nil {
			t.Fatal(err)
		}
	}
}

func selfSigned(t *testing.T, dir string) (certFile, keyFile string, pool *x509.CertPool) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ctxvault test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(crand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(key)
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}), 0o600)
	cert, _ := x509.ParseCertificate(der)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return
}

// HTTP and HTTPS at the same time, and the redirect from one to the other.
func TestHTTPAndHTTPS(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, pool := selfSigned(t, dir)
	c := newConfig(t, filepath.Join(dir, "data"), filepath.Join(dir, "m.db"))
	c.Server.HTTPS.Listen = "127.0.0.1:0"
	c.Server.HTTPS.CertFile, c.Server.HTTPS.KeyFile = certFile, keyFile
	if fs := c.Check(KindOK); len(fs) > 0 {
		t.Fatal(fs)
	}
	n := start(t, c)
	defer n.stop()
	plain := &node{t: t, base: "http://" + n.srv.HTTPAddr}
	secure := &node{t: t, base: "https://" + n.srv.HTTPSAddr,
		tls: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}}
	if resp, data := secure.req("PUT", "/v1/contexts/demo/over-tls", writeTok, doc(5000)); resp.StatusCode != 201 {
		t.Fatalf("https put: %d %s", resp.StatusCode, data)
	}
	if resp, got := plain.req("GET", "/v1/contexts/demo/over-tls", readTok, nil); resp.StatusCode != 200 || !bytes.Equal(got, doc(5000)) {
		t.Fatalf("http get of an https write: %d", resp.StatusCode)
	}
	if resp, _ := secure.req("GET", "/healthz", "", nil); resp.StatusCode != 200 {
		t.Fatalf("healthz over https: %d", resp.StatusCode)
	}
	if resp, data := plain.req("GET", "/readyz", "", nil); resp.StatusCode != 200 {
		t.Fatalf("readyz: %d %s", resp.StatusCode, data)
	}
	if resp, data := plain.req("GET", "/metrics", readTok, nil); resp.StatusCode != 200 || !strings.Contains(string(data), "ctxvault_http_requests_total") {
		t.Fatalf("metrics: %d", resp.StatusCode)
	}
	n.stop()

	c.Server.RedirectHTTPToHTTPS = true
	n = start(t, c)
	defer n.stop()
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get("http://" + n.srv.HTTPAddr + "/v1/contexts/demo/over-tls")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect || !strings.HasPrefix(resp.Header.Get("Location"), "https://") {
		t.Fatalf("redirect: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// Limits: body size, chunk count, and errors in the API's JSON form.
func TestLimits(t *testing.T) {
	dir := t.TempDir()
	c := newConfig(t, filepath.Join(dir, "data"), filepath.Join(dir, "m.db"))
	c.Limits.MaxBodyBytes = 10_000
	c.Limits.MaxChunks = 3
	n := start(t, c)
	defer n.stop()
	if resp, data := n.req("PUT", "/v1/contexts/demo/big", writeTok, make([]byte, 20_000)); resp.StatusCode != 413 {
		t.Fatalf("over max_body_bytes: %d %s", resp.StatusCode, data)
	}
	if resp, data := n.req("PUT", "/v1/contexts/demo/many?strategy=fixed&target=1024", writeTok, make([]byte, 9000)); resp.StatusCode != 413 || !strings.Contains(string(data), "too_many_chunks") {
		t.Fatalf("over max_chunks: %d %s", resp.StatusCode, data)
	}
	if resp, data := n.req("PUT", "/v1/contexts/Bad-NS/x", writeTok, []byte("x")); resp.StatusCode != 400 {
		t.Fatalf("bad namespace: %d %s", resp.StatusCode, data)
	}
	if resp, _ := n.req("GET", "/v1/contexts/demo/none", readTok, nil); resp.StatusCode != 404 {
		t.Fatalf("missing: %d", resp.StatusCode)
	}
}

// Only allowed client addresses reach the API; health checks may come from
// anywhere unless that is turned off, in which case other addresses are
// refused at the connection.
func TestAccessAllowList(t *testing.T) {
	dir := t.TempDir()
	mk := func(allow, proxies []string, healthAnywhere bool) *node {
		c := newConfig(t, filepath.Join(dir, "data"), filepath.Join(dir, "m.db"))
		c.Server.Access.Allow, c.Server.Access.TrustedProxies, c.Server.Access.HealthFromAnywhere = allow, proxies, healthAnywhere
		if fs := c.Check(KindOK); len(fs) > 0 {
			t.Fatal(fs)
		}
		return start(t, c)
	}

	// The test client is 127.0.0.1, which is not on this list.
	n := mk([]string{"10.9.9.9", "192.0.2.0/24"}, nil, true)
	resp, data := n.req("GET", "/v1/contexts/demo", adminTok, nil)
	if resp.StatusCode != 403 || !strings.Contains(string(data), "forbidden_source") {
		t.Fatalf("unlisted client: %d %s", resp.StatusCode, data)
	}
	if resp, _ := n.req("GET", "/healthz", "", nil); resp.StatusCode != 200 {
		t.Fatalf("health check from anywhere: %d", resp.StatusCode)
	}
	n.stop()

	// A host name on the list: localhost resolves to the loopback address.
	n = mk([]string{"localhost"}, nil, true)
	if resp, data := n.req("PUT", "/v1/contexts/demo/by-host", writeTok, []byte("allowed by host name")); resp.StatusCode != 201 {
		t.Fatalf("client allowed by host name: %d %s", resp.StatusCode, data)
	}
	n.stop()

	// Behind a trusted proxy (here: loopback) the forwarded address decides.
	n = mk([]string{"203.0.113.7"}, []string{"127.0.0.1"}, true)
	if resp, _ := n.req("GET", "/v1/contexts/demo", readTok, nil, "X-Forwarded-For", "203.0.113.7"); resp.StatusCode != 200 {
		t.Fatalf("forwarded allowed client: %d", resp.StatusCode)
	}
	if resp, _ := n.req("GET", "/v1/contexts/demo", readTok, nil, "X-Forwarded-For", "198.51.100.1"); resp.StatusCode != 403 {
		t.Fatalf("forwarded other client: %d", resp.StatusCode)
	}
	n.stop()

	// Without a proxy, a forged header does not help.
	n = mk([]string{"203.0.113.7"}, nil, true)
	if resp, _ := n.req("GET", "/v1/contexts/demo", readTok, nil, "X-Forwarded-For", "203.0.113.7"); resp.StatusCode != 403 {
		t.Fatalf("forged X-Forwarded-For was believed: %d", resp.StatusCode)
	}
	n.stop()

	// Health checks not exempt: an unlisted address is refused at the
	// connection, before any byte is read.
	n = mk([]string{"10.9.9.9"}, nil, false)
	defer n.stop()
	_, err := (&http.Client{Timeout: 3 * time.Second}).Get(n.base + "/healthz")
	if err == nil {
		t.Fatal("a connection from an unlisted address was served")
	}
}
