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
			// Missing secret files: the wording differs by operating system.
			if strings.Contains(m, "no such file") || strings.Contains(m, "cannot find the") || strings.Contains(m, "environment variable") || strings.Contains(m, "no token is configured") || strings.Contains(m, "set dsn") {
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
	c.Dir = t.TempDir()
	abs := filepath.Join(t.TempDir(), "m.db")
	for in, want := range map[string]string{
		"mapping/mapping.db":       filepath.Join(c.Dir, "mapping/mapping.db"),
		"file:data/m.db?_txlock=x": filepath.Join(c.Dir, "data/m.db") + "?_txlock=x",
		abs:                        abs,
		":memory:":                 ":memory:",
	} {
		if got := sqlitePath(c, "sqlite", in); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
	if got := sqlitePath(c, "postgres", "data/x"); got != "data/x" {
		t.Errorf("non-sqlite DSN changed: %s", got)
	}
}

// The mapping database may not live inside the chunk store.
func TestMappingOutsideChunkStore(t *testing.T) {
	c := config.Default()
	c.Dir = t.TempDir()
	c.Auth.Required = false
	c.Storage.DataDir = "data"
	for dsn, bad := range map[string]bool{"data/mapping.db": true, "./data/sub/m.db": true, "mapping/mapping.db": false, "data-mapping/m.db": false} {
		c.Mapping.Backends = []config.Backend{{Kind: "sqlite", DSN: dsn}}
		found := false
		for _, f := range c.Check(KindOK) {
			if strings.Contains(f.Msg, "inside storage.data_dir") {
				found = true
			}
		}
		if found != bad {
			t.Errorf("%s: refused=%v, want %v", dsn, found, bad)
		}
	}
}
