package app

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/config"
)

// The shipped configurations load and have no problem other than the
// secrets an operator supplies (files and environment variables).
func TestShippedConfigurations(t *testing.T) {
	files, _ := filepath.Glob("../../configs/examples/*.yaml")
	files = append(files, "../../configs/container.yaml")
	if len(files) < 10 {
		t.Fatalf("found only %d configuration files", len(files))
	}
	for _, f := range files {
		c, err := config.Load(f, nil)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, fd := range c.Check(KindOK) {
			m := fd.String()
			if strings.Contains(m, "no such file") || strings.Contains(m, "environment variable") || strings.Contains(m, "no token is configured") || strings.Contains(m, "set dsn") {
				continue
			}
			t.Errorf("%s: %s", filepath.Base(f), m)
		}
	}
}

// A relative SQLite path belongs to the configuration's directory, not to
// the directory the server happens to be started from.
func TestSQLitePathFollowsConfig(t *testing.T) {
	c := config.Default()
	c.Dir = "/etc/ctxvault"
	for in, want := range map[string]string{
		"data/mapping.db":          "/etc/ctxvault/data/mapping.db",
		"file:data/m.db?_txlock=x": "/etc/ctxvault/data/m.db?_txlock=x",
		"/var/lib/ctxvault/m.db":   "/var/lib/ctxvault/m.db",
		":memory:":                 ":memory:",
	} {
		if got := sqlitePath(c, "sqlite", in); got != filepath.FromSlash(want) && got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
	if got := sqlitePath(c, "postgres", "data/x"); got != "data/x" {
		t.Errorf("non-sqlite DSN changed: %s", got)
	}
}
