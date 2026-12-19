// Command ctxvault runs the CtxVault server and talks to it.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/snclabs/ctxvault/internal/app"
	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/bundle"
	"github.com/snclabs/ctxvault/internal/chunker"
	"github.com/snclabs/ctxvault/internal/config"
	"github.com/snclabs/ctxvault/internal/version"
)

const usage = `ctxvault - context chunk store with address mapping in your databases

Server:
  ctxvault serve   [--config FILE]           run the server
  ctxvault check   [--config FILE] [--connect]
                                             validate the configuration; --connect also opens
                                             every database and creates missing tables/keys
  ctxvault init    --dir DIR [--kind KIND] [--dsn DSN]
                                             write a starting configuration and tokens
  ctxvault token                             print a new random token
  ctxvault drivers                           list compiled-in database drivers and versions
  ctxvault chunk   FILE [--strategy S] [--target N]
                                             show how a file would be split, offline
  ctxvault health  [--url URL] [--ready]     exit 0 when the server answers (for health checks)
  ctxvault version

Client (flags or CTXVAULT_URL, CTXVAULT_TOKEN, CTXVAULT_CA_FILE):
  ctxvault put      NS [ID] [--file F] [--type T] [--label k=v]... [--strategy S]
  ctxvault get      NS ID [--out F]
  ctxvault manifest NS ID
  ctxvault ls       NS [--after ID] [--limit N]
  ctxvault rm       NS ID
  ctxvault related  NS ID [--namespace NS]... [--no-content]
                    every other stored context sharing an address with NS/ID, with content
  ctxvault lookup   [--address A]... [--file F] [--namespace NS]... [--refs] [--no-content]
                    every context sharing at least one address with A... (or
                    with F, split the way it would be stored), with its content
  ctxvault backends
  ctxvault gc       [--apply]

Moving to another machine (admin token; or --config FILE to work on the
files and databases directly while the server is stopped):
  ctxvault export   --out FILE.cvb [--namespace NS]...   chunks + address maps in one file
  ctxvault import   --in FILE.cvb                        verify chunks, record maps on this node

Changing or introducing the address key (admin token, or --config FILE):
  ctxvault readdress [--namespace NS]... [--apply]       remake addresses under the current key

The configuration file defaults to $CTXVAULT_CONFIG or ./ctxvault.yaml.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "check":
		err = check(args)
	case "init":
		err = initCmd(args)
	case "token":
		fmt.Println(newToken())
	case "drivers":
		drivers()
	case "chunk":
		err = chunkCmd(args)
	case "health":
		err = health(args)
	case "version", "--version", "-v":
		fmt.Println("ctxvault " + version.String())
	case "export", "import":
		err = transfer(cmd, args)
	case "readdress":
		err = readdress(args)
	case "put", "get", "manifest", "ls", "rm", "backends", "gc", "lookup", "related":
		err = client(cmd, args)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ctxvault:", err)
		os.Exit(1)
	}
}

func configPath(fs *flag.FlagSet) *string {
	def := os.Getenv("CTXVAULT_CONFIG")
	if def == "" {
		def = "ctxvault.yaml"
	}
	return fs.String("config", def, "configuration file")
}

func loadChecked(path string) (*config.Config, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("configuration file: %w (create one with `ctxvault init --dir DIR`)", err)
	}
	c, err := config.Load(path, os.Environ())
	if err != nil {
		return nil, err
	}
	if fs := c.Check(app.KindOK); len(fs) > 0 {
		var b strings.Builder
		b.WriteString("the configuration has problems:")
		for _, f := range fs {
			b.WriteString("\n  - " + f.String())
		}
		return nil, errors.New(b.String())
	}
	return c, nil
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	path := configPath(fs)
	fs.Parse(args)
	c, err := loadChecked(*path)
	if err != nil {
		return err
	}
	log := app.Logger(c)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	s, err := app.Start(ctx, c, log)
	if err != nil {
		return err
	}
	<-ctx.Done()
	log.Info("shutting down", "grace", c.Server.ShutdownTimeout.D().String())
	sctx, scancel := context.WithTimeout(context.Background(), c.Server.ShutdownTimeout.D())
	defer scancel()
	err = s.Shutdown(sctx)
	log.Info("stopped")
	return err
}

func check(args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	path := configPath(fs)
	connect := fs.Bool("connect", false, "open every database and create missing objects")
	fs.Parse(args)
	c, err := loadChecked(*path)
	if err != nil {
		return err
	}
	fmt.Println("configuration ok:", *path)
	if !*connect {
		return nil
	}
	log := app.Logger(c)
	bs, err := app.OpenBackends(context.Background(), c, log, 0)
	if err != nil {
		return err
	}
	for _, b := range bs {
		fmt.Printf("database %s (%s): ok\n", b.Name, b.Kind)
		l := b.Layout()
		keys := make([]string, 0, len(l))
		for k := range l {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("  %-9s %s\n", k, l[k])
		}
		b.Close()
	}
	return nil
}

func health(args []string) error {
	fs := flag.NewFlagSet("health", flag.ExitOnError)
	u := fs.String("url", envOr("CTXVAULT_URL", "http://127.0.0.1:8080"), "server URL")
	ready := fs.Bool("ready", false, "check readiness (databases reachable) instead of liveness")
	insecure := fs.Bool("insecure", false, "skip HTTPS certificate verification")
	fs.Parse(args)
	path := "/healthz"
	if *ready {
		path = "/readyz"
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: *insecure, MinVersion: tls.VersionTLS12}
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(strings.TrimSuffix(*u, "/") + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	fmt.Print(string(body))
	return nil
}

func newToken() string {
	var b [24]byte
	rand.Read(b[:])
	return "cvt_" + base64.RawURLEncoding.EncodeToString(b[:])
}

func drivers() {
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tALIASES\tDRIVER MODULE\tVERSION")
	for _, d := range backend.Drivers() {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", d.Kind, strings.Join(d.Aliases, ","), d.Module, d.Version)
	}
	tw.Flush()
}

func chunkCmd(args []string) error {
	fs := flag.NewFlagSet("chunk", flag.ExitOnError)
	strategy := fs.String("strategy", "auto", "auto, text, cdc or fixed")
	target := fs.Int("target", 0, "target chunk size in bytes")
	ctype := fs.String("type", "", "media type (helps auto)")
	if len(args) == 0 {
		return errors.New("usage: ctxvault chunk FILE [--strategy S] [--target N]")
	}
	fs.Parse(args[1:])
	data, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	o := chunker.Options{Strategy: chunker.Resolve(*strategy, *ctype, data), Target: *target}
	if o.Target > 0 {
		d := chunker.Defaults(o.Strategy)
		o.Min, o.Max = min(d.Min, o.Target), max(d.Max, o.Target)
	}
	o, err = o.Normalize()
	if err != nil {
		return err
	}
	ends := chunker.Split(data, o)
	fmt.Printf("strategy %s, %d bytes, %d chunks (min %d, target %d, max %d)\n", o.Strategy, len(data), len(ends), o.Min, o.Target, o.Max)
	prev := 0
	for i, e := range ends {
		preview := strings.Join(strings.Fields(string(data[prev:min(prev+60, e)])), " ")
		if o.Strategy != chunker.Text {
			preview = ""
		}
		fmt.Printf("%5d  offset %-9d size %-7d %s\n", i, prev, e-prev, preview)
		prev = e
	}
	return nil
}

// ---- init ----------------------------------------------------------------

var sampleDSN = map[string]string{
	"sqlite":        "mapping/mapping.db", // outside data_dir: the chunk store holds only chunks
	"postgres":      "postgres://ctxvault:CHANGE_ME@127.0.0.1:5432/ctxvault?sslmode=disable",
	"mysql":         "mysql://ctxvault:CHANGE_ME@127.0.0.1:3306/ctxvault",
	"oracle":        "oracle://ctxvault:CHANGE_ME@127.0.0.1:1521/FREEPDB1",
	"sqlserver":     "sqlserver://ctxvault:CHANGE_ME@127.0.0.1:1433?database=ctxvault",
	"redis":         "redis://:CHANGE_ME@127.0.0.1:6379/0",
	"mongodb":       "mongodb://ctxvault:CHANGE_ME@127.0.0.1:27017/ctxvault",
	"cassandra":     "cassandra://cassandra:CHANGE_ME@127.0.0.1:9042/ctxvault",
	"dynamodb":      "dynamodb://aws?region=ap-northeast-2",
	"elasticsearch": "https://elastic:CHANGE_ME@127.0.0.1:9200",
}

func initCmd(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	dir := fs.String("dir", "", "directory to create")
	kind := fs.String("kind", "sqlite", "mapping database kind")
	dsn := fs.String("dsn", "", "connection string (written to secrets/dsn)")
	force := fs.Bool("force", false, "overwrite existing files")
	fs.Parse(args)
	if *dir == "" {
		return errors.New("--dir is required")
	}
	canon, ok := backend.Canonical(*kind)
	if !ok {
		return fmt.Errorf("unknown kind %q (see `ctxvault drivers`)", *kind)
	}
	if *dsn == "" {
		*dsn = sampleDSN[canon]
	}
	files := map[string]string{
		"ctxvault.yaml":       fmt.Sprintf(configTemplate, *kind),
		"secrets/admin.token": newToken() + "\n",
		"secrets/app.token":   newToken() + "\n",
		"secrets/peer.token":  newToken() + "\n",
		"secrets/address.key": newToken() + newToken() + "\n",
		"secrets/dsn":         *dsn + "\n",
	}
	for name := range files {
		p := filepath.Join(*dir, name)
		if _, err := os.Stat(p); err == nil && !*force {
			return fmt.Errorf("%s exists (use --force to overwrite)", p)
		}
	}
	for name, content := range files {
		p := filepath.Join(*dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return err
		}
		mode := os.FileMode(0o640)
		if strings.HasPrefix(name, "secrets/") {
			mode = 0o600
		}
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			return err
		}
	}
	fmt.Printf("wrote %s\n  ctxvault.yaml          configuration (mapping database kind %s)\n  secrets/dsn            connection string%s\n  secrets/*.token        admin, app (read/write) and peer tokens\n\nnext:\n  ctxvault check --config %s --connect\n  ctxvault serve --config %s\n",
		*dir, canon, map[bool]string{true: " - EDIT the password placeholder", false: ""}[strings.Contains(*dsn, "CHANGE_ME")],
		filepath.Join(*dir, "ctxvault.yaml"), filepath.Join(*dir, "ctxvault.yaml"))
	return nil
}

const configTemplate = `# CtxVault configuration. Every setting can be overridden with an environment
# variable: CTXVAULT_ + path in upper case with "__" between levels, for
# example CTXVAULT_SERVER__HTTP__LISTEN=":8080". See docs/configuration.md.
config_version: 1

node:
  # Kept in <data_dir>/node.id when empty, so it stays the same across restarts.
  id: ""
  # How other CtxVault nodes reach this one to fetch chunks it holds.
  advertise_url: ""

server:
  # Who may connect. Empty = any address (tokens are still required).
  # IP addresses, CIDR ranges and host names; host names are resolved again
  # every refresh interval. Other CtxVault nodes must be listed too.
  access:
    allow: []             # e.g. ["10.0.4.21", "10.20.0.0/16", "app1.internal"]
    trusted_proxies: []   # load balancers whose X-Forwarded-For is believed
    refresh: 60s
    health_from_anywhere: true   # /healthz and /readyz stay reachable for probes
  http:
    listen: "127.0.0.1:8080"
  https:
    listen: ""            # e.g. ":8443"; needs cert_file and key_file
    cert_file: ""
    key_file: ""
    client_ca_file: ""    # set to require client certificates
    min_version: "1.2"
  redirect_http_to_https: false

auth:
  required: true
  tokens:
    - name: admin
      role: admin
      token_file: secrets/admin.token
    - name: app
      role: write
      token_file: secrets/app.token
    - name: peer
      role: read
      token_file: secrets/peer.token

storage:
  # Chunk files live here, named by their addresses, and nothing else. Keep
  # it on persistent storage: the addresses in the mapping databases point
  # at these files. The mapping database may not be inside it.
  data_dir: data
  max_bytes: 0            # 0 = no limit; e.g. 50GiB
  compression: auto
  sync: true
  # Keyed addresses: an address in the mapping database cannot be reproduced
  # (or a guessed paragraph confirmed) without this key. Set it before the
  # first context is stored; every node sharing contexts needs the same key.
  address_key_file: secrets/address.key

chunking:
  strategy: auto          # auto, text, cdc, fixed
  target: 0               # 0 = the strategy's default
  allow_client_override: true
  sentence_marks: true    # relate contexts that share a sentence, not only a paragraph
  mark_min_chars: 12      # sentences shorter than this get no mark

limits:
  max_body_bytes: 64MiB
  max_chunks: 50000       # a paragraph and the blank lines after it are two chunks
  max_concurrent_requests: 256
  max_list: 1000

mapping:
  write_policy: all       # all, primary, any
  startup_wait: 60s
  backends:
    - name: main
      kind: %s
      dsn_file: secrets/dsn
      prefix: ctxvault
      # template: "{prefix}_{object}"         names of tables, collections, keys
      per_namespace: false                     # true = tables per namespace
      auto_create: true                        # create missing tables, indexes, keys
      timeout: 10s
      max_open: 20
      max_idle: 5
      # driver_version: ""                     require this driver version

lookup:
  cache_ttl: 0            # e.g. 30s: keep address maps in memory for lookups (never on disk)

peers:
  token_file: secrets/peer.token
  timeout: 30s
  replicate_on_read: true

gc:
  interval: 0             # e.g. 6h; 0 = only on request
  grace: 1h

log:
  level: info
  format: json
`

// ---- client ----------------------------------------------------------------

type clientFlags struct {
	server, token, caFile string
	insecure              bool
}

func (c *clientFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&c.server, "server", envOr("CTXVAULT_URL", "http://127.0.0.1:8080"), "server URL")
	fs.StringVar(&c.token, "token", os.Getenv("CTXVAULT_TOKEN"), "bearer token (or CTXVAULT_TOKEN)")
	fs.StringVar(&c.caFile, "ca-file", os.Getenv("CTXVAULT_CA_FILE"), "CA certificate for HTTPS")
	fs.BoolVar(&c.insecure, "insecure", false, "skip HTTPS certificate verification")
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func (c *clientFlags) do(method, path string, body io.Reader, ctype string) (*http.Response, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if c.caFile != "" || c.insecure {
		tc := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: c.insecure}
		if c.caFile != "" {
			pem, err := os.ReadFile(c.caFile)
			if err != nil {
				return nil, err
			}
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(pem)
			tc.RootCAs = pool
		}
		tr.TLSClientConfig = tc
	}
	req, err := http.NewRequest(method, strings.TrimSuffix(c.server, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return (&http.Client{Transport: tr, Timeout: 10 * time.Minute}).Do(req)
}

// splitArgs separates positional arguments from flags so that flags may
// follow them ("ctxvault get ns id --out f").
func splitArgs(args []string) (pos, flags []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && a != "--apply" && a != "--insecure" && a != "--refs" && a != "--no-content" {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	return
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func client(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	var cf clientFlags
	cf.register(fs)
	file := fs.String("file", "-", "input file for put (- = stdin)")
	out := fs.String("out", "-", "output file for get (- = stdout)")
	ctype := fs.String("type", "", "media type for put")
	strategy := fs.String("strategy", "", "chunking strategy for put")
	after := fs.String("after", "", "list after this id")
	limit := fs.Int("limit", 100, "list at most this many")
	apply := fs.Bool("apply", false, "gc: remove chunks (default is a dry run)")
	withRefs := fs.Bool("refs", false, "lookup: include each match's full address list")
	noContent := fs.Bool("no-content", false, "lookup: list the matching contexts without their content")
	var addrs, lookNS multi
	fs.Var(&addrs, "address", "lookup: a chunk address (repeatable)")
	fs.Var(&lookNS, "namespace", "lookup: only this namespace (repeatable)")
	var labels multi
	fs.Var(&labels, "label", "label key=value for put (repeatable)")
	pos, flags := splitArgs(args)
	fs.Parse(flags)
	need := func(n int, form string) error {
		if len(pos) < n {
			return fmt.Errorf("usage: ctxvault %s %s", cmd, form)
		}
		return nil
	}
	var resp *http.Response
	var err error
	switch cmd {
	case "put":
		if err := need(1, "NS [ID] [--file F]"); err != nil {
			return err
		}
		var in io.Reader = os.Stdin
		if *file != "-" {
			f, err := os.Open(*file)
			if err != nil {
				return err
			}
			defer f.Close()
			in = f
			if *ctype == "" {
				*ctype = mime.TypeByExtension(filepath.Ext(*file))
			}
		}
		data, err := io.ReadAll(in)
		if err != nil {
			return err
		}
		q := url.Values{}
		for _, l := range labels {
			q.Add("label", l)
		}
		if *strategy != "" {
			q.Set("strategy", *strategy)
		}
		path, method := "/v1/contexts/"+url.PathEscape(pos[0]), http.MethodPost
		if len(pos) > 1 {
			path, method = path+"/"+url.PathEscape(pos[1]), http.MethodPut
		}
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		resp, err = cf.do(method, path, bytes.NewReader(data), *ctype)
		if err != nil {
			return err
		}
	case "get":
		if err := need(2, "NS ID [--out F]"); err != nil {
			return err
		}
		resp, err = cf.do(http.MethodGet, "/v1/contexts/"+url.PathEscape(pos[0])+"/"+url.PathEscape(pos[1]), nil, "")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return replyError(resp)
		}
		w := io.Writer(os.Stdout)
		if *out != "-" {
			f, err := os.Create(*out)
			if err != nil {
				return err
			}
			defer f.Close()
			w = f
		}
		_, err = io.Copy(w, resp.Body)
		return err
	case "manifest":
		if err := need(2, "NS ID"); err != nil {
			return err
		}
		resp, err = cf.do(http.MethodGet, "/v1/contexts/"+url.PathEscape(pos[0])+"/"+url.PathEscape(pos[1])+"/manifest", nil, "")
	case "ls":
		if err := need(1, "NS [--after ID] [--limit N]"); err != nil {
			return err
		}
		resp, err = cf.do(http.MethodGet, fmt.Sprintf("/v1/contexts/%s?after=%s&limit=%d", url.PathEscape(pos[0]), url.QueryEscape(*after), *limit), nil, "")
	case "rm":
		if err := need(2, "NS ID"); err != nil {
			return err
		}
		resp, err = cf.do(http.MethodDelete, "/v1/contexts/"+url.PathEscape(pos[0])+"/"+url.PathEscape(pos[1]), nil, "")
	case "backends":
		resp, err = cf.do(http.MethodGet, "/v1/backends", nil, "")
	case "related":
		if err := need(2, "NS ID [--namespace NS]... [--no-content]"); err != nil {
			return err
		}
		q := url.Values{}
		for _, n := range lookNS {
			q.Add("namespace", n)
		}
		if *noContent {
			q.Set("include_content", "false")
		}
		resp, err = cf.do(http.MethodGet, "/v1/contexts/"+url.PathEscape(pos[0])+"/"+url.PathEscape(pos[1])+"/related?"+q.Encode(), nil, "")
	case "lookup":
		if *file != "-" {
			data, err := os.ReadFile(*file)
			if err != nil {
				return err
			}
			q := url.Values{"from": {"content"}}
			for _, n := range lookNS {
				q.Add("namespace", n)
			}
			if *withRefs {
				q.Set("include_refs", "true")
			}
			if *noContent {
				q.Set("include_content", "false")
			}
			if *strategy != "" {
				q.Set("strategy", *strategy)
			}
			if *ctype == "" {
				*ctype = mime.TypeByExtension(filepath.Ext(*file))
			}
			resp, err = cf.do(http.MethodPost, "/v1/lookup?"+q.Encode(), bytes.NewReader(data), *ctype)
			if err != nil {
				return err
			}
			break
		}
		if len(addrs) == 0 {
			return errors.New("usage: ctxvault lookup --address A [--address B]... | --file F")
		}
		body, _ := json.Marshal(map[string]any{"addresses": addrs, "namespaces": lookNS, "include_refs": *withRefs, "include_content": !*noContent})
		resp, err = cf.do(http.MethodPost, "/v1/lookup", bytes.NewReader(body), "application/json")
	case "gc":
		resp, err = cf.do(http.MethodPost, fmt.Sprintf("/v1/admin/gc?dry_run=%t", !*apply), nil, "")
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return replyError(resp)
	}
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}

// transfer exports or imports a bundle, through the server or, with
// --config, directly on the chunk store and the mapping databases.
func transfer(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	var cf clientFlags
	cf.register(fs)
	cfgPath := fs.String("config", "", "work directly on this configuration's store and databases (server stopped)")
	out := fs.String("out", "", "export: bundle file to write")
	in := fs.String("in", "", "import: bundle file to read")
	var nss multi
	fs.Var(&nss, "namespace", "export: only this namespace (repeatable)")
	fs.Parse(args)
	if cmd == "export" && *out == "" || cmd == "import" && *in == "" {
		return fmt.Errorf("usage: ctxvault export --out FILE.cvb [--namespace NS]... | ctxvault import --in FILE.cvb")
	}
	if *cfgPath != "" {
		c, err := loadChecked(*cfgPath)
		if err != nil {
			return err
		}
		ctx := context.Background()
		v, closeFn, err := app.OpenVault(ctx, c, app.Logger(c))
		if err != nil {
			return err
		}
		defer closeFn()
		if cmd == "export" {
			f, err := os.Create(*out)
			if err != nil {
				return err
			}
			sum, err := bundle.Export(ctx, v, f, nss)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				os.Remove(*out)
				return err
			}
			return printJSON(sum)
		}
		f, err := os.Open(*in)
		if err != nil {
			return err
		}
		defer f.Close()
		rep, err := bundle.Import(ctx, v, f)
		if err != nil {
			return err
		}
		return printJSON(rep)
	}
	if cmd == "export" {
		q := url.Values{}
		for _, n := range nss {
			q.Add("namespace", n)
		}
		resp, err := cf.do(http.MethodGet, "/v1/admin/export?"+q.Encode(), nil, "")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return replyError(resp)
		}
		f, err := os.Create(*out)
		if err != nil {
			return err
		}
		n, err := io.Copy(f, resp.Body)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(*out)
			return err
		}
		fmt.Printf("wrote %s (%d bytes)\n", *out, n)
		return nil
	}
	f, err := os.Open(*in)
	if err != nil {
		return err
	}
	defer f.Close()
	resp, err := cf.do(http.MethodPost, "/v1/admin/import", f, "application/gzip")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusMultiStatus {
		return replyError(resp)
	}
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}

// readdress remakes addresses under the current address key, through the
// server or, with --config, directly (server stopped).
func readdress(args []string) error {
	fs := flag.NewFlagSet("readdress", flag.ExitOnError)
	var cf clientFlags
	cf.register(fs)
	cfgPath := fs.String("config", "", "work directly on this configuration's store and databases (server stopped)")
	apply := fs.Bool("apply", false, "rewrite (default is a dry run that only counts)")
	var nss multi
	fs.Var(&nss, "namespace", "only this namespace (repeatable)")
	fs.Parse(args)
	if *cfgPath != "" {
		c, err := loadChecked(*cfgPath)
		if err != nil {
			return err
		}
		v, closeFn, err := app.OpenVault(context.Background(), c, app.Logger(c))
		if err != nil {
			return err
		}
		defer closeFn()
		rep, err := v.Readdress(context.Background(), nss, !*apply)
		if err != nil {
			return err
		}
		return printJSON(rep)
	}
	q := url.Values{"dry_run": {fmt.Sprint(!*apply)}}
	for _, n := range nss {
		q.Add("namespace", n)
	}
	resp, err := cf.do(http.MethodPost, "/v1/admin/readdress?"+q.Encode(), nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return replyError(resp)
	}
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func replyError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var e struct {
		Error struct {
			Code    string            `json:"code"`
			Message string            `json:"message"`
			Details map[string]string `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		msg := fmt.Sprintf("%s: %s", resp.Status, e.Error.Message)
		for k, v := range e.Error.Details {
			msg += fmt.Sprintf("\n  %s: %s", k, v)
		}
		return errors.New(msg)
	}
	return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
}
