//go:build !no_postgres

package sqlstore

import (
	_ "github.com/jackc/pgx/v5/stdlib" // registers "pgx"

	"github.com/snclabs/ctxvault/internal/backend"
)

func init() {
	register(postgres,
		[]string{"postgresql", "cockroachdb", "yugabytedb", "timescaledb", "alloydb", "aurora-postgresql"},
		"github.com/jackc/pgx/v5",
		func(c backend.Config) (string, error) { return c.DSN, nil })
}
