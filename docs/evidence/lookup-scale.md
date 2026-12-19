# Lookup over many contexts

`TestLookupScale` (internal/app/scale_test.go), run with
`CTXVAULT_SCALE=20000` through `scripts/test-databases.sh` on one Linux
x86-64 machine (Go 1.27.5; PostgreSQL 18.7, MariaDB 11.8.6, Redis 8.0.5 and
the server on the same host). 20,000 contexts of 12 chunks each; the queried
address is shared by exactly two of them. Every mode returned those two.

| Database | One streaming pass (`Scan`) | List, then Get with 16 in flight | From memory (`lookup.cache_ttl`) |
|---|---|---|---|
| SQLite | 149 ms | 1,189 ms | 9 ms |
| PostgreSQL 18 | 150 ms | 1,450 ms | 9 ms |
| MariaDB 11.8 | 127 ms | 743 ms | 10 ms |
| Redis 8 | 212 ms | 477 ms | 11 ms |

SQL databases, Redis and MongoDB read a namespace in one pass; the other
kinds use List and Get. Times grow linearly with the number of contexts in
the namespaces searched. With `lookup.cache_ttl` the address maps read by a
lookup stay in memory (never on disk) for that long; this node's own writes
and deletes update them at once, other nodes' writes appear when the cache
expires.
