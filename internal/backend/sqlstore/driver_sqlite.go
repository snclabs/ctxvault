//go:build !no_sqlite

package sqlstore

import (
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // registers "sqlite"; pure Go, no C compiler needed

	"github.com/snclabs/ctxvault/internal/backend"
)

func init() {
	register(sqlite, []string{"sqlite3"}, "modernc.org/sqlite", sqliteDSN)
}

// sqliteDSN accepts a file path or a file: URI and adds the settings that
// make concurrent writers wait instead of failing.
func sqliteDSN(c backend.Config) (string, error) {
	dsn := strings.TrimPrefix(c.DSN, "sqlite://")
	path := strings.TrimPrefix(dsn, "file:")
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	if path != "" && path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return "", err
		}
	}
	if !strings.HasPrefix(dsn, "file:") {
		dsn = "file:" + dsn
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	for _, kv := range [][2]string{
		{"busy_timeout", "_pragma=busy_timeout(10000)"},
		{"journal_mode", "_pragma=journal_mode(WAL)"},
		{"_txlock", "_txlock=immediate"},
	} {
		if !strings.Contains(dsn, kv[0]) {
			dsn += sep + kv[1]
			sep = "&"
		}
	}
	return dsn, nil
}
