# Database drivers

Drivers are Go modules compiled into the binary. `ctxvault drivers` and
`GET /v1/version` show which ones a binary contains and their versions.

| Kind | Module | Licence |
|---|---|---|
| postgres | github.com/jackc/pgx/v5 | MIT |
| mysql | github.com/go-sql-driver/mysql | MPL-2.0 |
| oracle | github.com/sijms/go-ora/v2 | MIT |
| sqlserver | github.com/microsoft/go-mssqldb | BSD-3-Clause |
| sqlite | modernc.org/sqlite | BSD-3-Clause |
| redis | github.com/redis/go-redis/v9 | BSD-2-Clause |
| mongodb | go.mongodb.org/mongo-driver/v2 | Apache-2.0 |
| cassandra | github.com/gocql/gocql | Apache-2.0 |
| dynamodb, elasticsearch | built in (standard library HTTP) | — |

## Changing a version

```bash
sh scripts/drivers.sh list                    # versions in go.mod
sh scripts/drivers.sh versions oracle         # available versions
sh scripts/drivers.sh set oracle v2.8.24      # pin (several: KIND VERSION KIND VERSION …)
sh scripts/build.sh && dist/host/ctxvault drivers
sh scripts/licenses.sh                        # refresh THIRD_PARTY_LICENSES.md
```

Windows: `.\scripts\drivers.ps1 list | versions KIND | set KIND VERSION …`.

Container image: `docker build --build-arg DRIVER_VERSIONS="oracle=v2.8.24 postgres=v5.12.0" .`
(Compose: `CTXVAULT_DRIVER_VERSIONS` in `.env`).

A newer or older driver may behave differently; run the contract tests
against your database after changing one (see [databases.md](databases.md)).

## Requiring a version at start

```yaml
mapping:
  backends:
    - kind: oracle
      driver_version: v2.8.24
```

The server refuses to start, naming the version it has and how to rebuild,
when the binary contains another version. This keeps a fleet on the driver
version you tested.

## Leaving drivers out

Each driver is behind a build tag. Leaving unused ones out makes the binary
smaller and removes their code entirely:

```bash
sh scripts/build.sh --tags "no_oracle no_sqlserver no_cassandra"
```

Tags: `no_postgres`, `no_mysql`, `no_oracle`, `no_sqlserver`, `no_sqlite`,
`no_redis`, `no_mongodb`, `no_cassandra`, `no_dynamodb`, `no_elasticsearch`.
A configuration that names a kind left out is refused by `ctxvault check`.
