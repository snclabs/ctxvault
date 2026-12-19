//go:build !no_oracle

package sqlstore

import (
	go_ora "github.com/sijms/go-ora/v2" // registers "oracle"

	"github.com/snclabs/ctxvault/internal/backend"
)

func init() {
	// The chunk map is a CLOB: bound and scanned through the driver's type.
	oracle.bindText = func(v string) any { return go_ora.Clob{String: v, Valid: true} }
	oracle.scanText = func() (any, func() string) {
		var c go_ora.Clob
		return &c, func() string { return c.String }
	}
	// oracle://user:password@host:1521/service_name
	register(oracle, nil, "github.com/sijms/go-ora/v2",
		func(c backend.Config) (string, error) { return c.DSN, nil })
}
