package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	os.MkdirAll(filepath.Dir(p), 0o750)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const base = `config_version: 1
auth:
  tokens:
    - name: admin
      role: admin
      token_file: secrets/admin.token
storage:
  max_bytes: 2GiB
limits:
  max_body_bytes: 8MiB
mapping:
  backends:
    - kind: sqlite
      dsn: mapping/map.db
      timeout: 5s
`

func TestLoadOverridesAndSecrets(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "secrets/admin.token", "0123456789abcdef0123\n")
	p := write(t, dir, "ctxvault.yaml", base)
	c, err := Load(p, []string{"CTXVAULT_SERVER__HTTP__LISTEN=:9090", "CTXVAULT_MAPPING__BACKENDS__0__PREFIX=app", "CTXVAULT_PG_DSN=ignored"})
	if err != nil {
		t.Fatal(err)
	}
	if fs := c.Check(func(string) bool { return true }); len(fs) > 0 {
		t.Fatalf("findings: %v", fs)
	}
	if c.Server.HTTP.Listen != ":9090" || c.Mapping.Backends[0].Prefix != "app" {
		t.Fatalf("environment overrides not applied: %+v", c.Server.HTTP)
	}
	if c.Storage.MaxBytes != 2<<30 || c.Limits.MaxBodyBytes != 8<<20 {
		t.Fatalf("sizes: %d %d", c.Storage.MaxBytes, c.Limits.MaxBodyBytes)
	}
	if c.Mapping.Backends[0].Timeout.D() != 5*time.Second || c.Auth.Tokens[0].Value != "0123456789abcdef0123" {
		t.Fatalf("timeout or token: %+v", c.Mapping.Backends[0])
	}
	if c.Mapping.Backends[0].Name != "sqlite0" {
		t.Fatalf("default backend name: %q", c.Mapping.Backends[0].Name)
	}
}

func TestCheckReportsProblems(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "ctxvault.yaml", `config_version: 1
server:
  https:
    listen: ":8443"
auth:
  tokens:
    - name: short
      role: owner
      token: abc
mapping:
  write_policy: most
  backends:
    - kind: nosuchdb
      dsn: x
gc:
  grace: 5s
`)
	c, err := Load(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	fs := c.Check(func(k string) bool { return k != "nosuchdb" })
	all := ""
	for _, f := range fs {
		all += f.String() + "\n"
	}
	for _, want := range []string{"cert_file and key_file", "use read, write or admin", "at least 16 characters", "mapping.write_policy", "not supported by this build", "gc.grace"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing finding %q in:\n%s", want, all)
		}
	}
}

func TestUnknownKeysAreRefused(t *testing.T) {
	p := write(t, t.TempDir(), "ctxvault.yaml", "config_version: 1\nstorage:\n  datadir: x\n")
	if _, err := Load(p, nil); err == nil || !strings.Contains(err.Error(), "datadir") {
		t.Fatalf("a misspelled key was accepted: %v", err)
	}
}

// The node id is created once and read back on every later start.
func TestNodeIDSurvivesRestart(t *testing.T) {
	c := Default()
	c.Dir = t.TempDir()
	a, err := c.NodeID()
	if err != nil || a == "" {
		t.Fatal(err)
	}
	b, _ := c.NodeID()
	if a != b {
		t.Fatalf("node id changed: %s -> %s", a, b)
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"512": 512, "1KiB": 1024, "1.5MiB": 1572864, "2GB": 2e9, "10 MiB": 10 << 20} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("%s: %d %v", in, got, err)
		}
	}
	if _, err := ParseSize("lots"); err == nil {
		t.Error("nonsense accepted")
	}
}
