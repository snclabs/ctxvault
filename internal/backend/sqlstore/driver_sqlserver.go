//go:build !no_sqlserver

package sqlstore

import (
	_ "github.com/microsoft/go-mssqldb" // registers "sqlserver"

	"github.com/snclabs/ctxvault/internal/backend"
)

func init() {
	// sqlserver://user:password@host:1433?database=name
	register(sqlserver, []string{"mssql", "azuresql"}, "github.com/microsoft/go-mssqldb",
		func(c backend.Config) (string, error) { return c.DSN, nil })
}
