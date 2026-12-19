# Lookup over many contexts

`TestLookupScale` (internal/app/scale_test.go), run with
`CTXVAULT_SCALE=20000` through `scripts/test-databases.sh` on one Linux
x86-64 machine (Go 1.27.5; PostgreSQL 18.7, MariaDB 11.8.6, Redis 8.0.5 and
the server in the same host). 20,000 contexts of 12 chunks each; the queried
address is shared by exactly two of them. Both modes returned those two.

| Database | One streaming pass (`Scan`) | List, then Get with 16 in flight |
|---|---|---|
| SQLite | 129 ms | 1,023 ms |
| PostgreSQL 18 | 134 ms | 1,405 ms |
| MariaDB 11.8 | 128 ms | 804 ms |
| Redis 8 | 198 ms | 468 ms |

SQL databases, Redis and MongoDB read a namespace in one pass; the other
kinds use List and Get. Times grow linearly with the number of contexts in
the namespaces searched.
