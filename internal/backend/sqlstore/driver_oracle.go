//go:build !no_oracle

package sqlstore

import (
	_ "github.com/sijms/go-ora/v2" // registers "oracle"

	"github.com/snclabs/ctxvault/internal/backend"
)

func init() {
	// oracle://user:password@host:1521/service_name
	register(oracle, nil, "github.com/sijms/go-ora/v2",
		func(c backend.Config) (string, error) { return c.DSN, nil })
}
