# Verification record — 0.2.0

Run on Linux x86-64 (Ubuntu 26.04, Go 1.27.5) on 2026-12-19. "PASS" means
the check ran and passed; "NOT RUN" means it did not run here and nothing is
claimed about it.

| Check | Result | Log |
|---|---|---|
| `gofmt -l .` empty, `go vet ./...` | PASS | — |
| Unit tests: chunker (lossless, bounds, UTF-8, paragraph preference, shift resistance), chunk store (dedup, reopen, corruption, quota), naming, configuration | PASS | test-databases.log |
| One record per context: one row for contexts of 1, 1,201 and 10,000 chunks, no chunk-row table, 10,000-chunk map under 500 KB; chunk map encoding round trip and rejection of damaged maps; schema-1 database refused | PASS | test-databases.log |
| Lookup with any overlap: one shared address returns the context, several queried addresses return every context sharing any of them, across namespaces or limited to some, by content, by one address, none when nothing is shared, refusal of a malformed address — SQLite, PostgreSQL 18, MariaDB 11.8, Redis 8 | PASS | test-databases.log |
| Chunk store holds only address-named chunk files and the node id; a SQLite mapping file inside it is refused | PASS | test-databases.log |
| Keyed addresses: keyed and plain addresses verify only as they should; nodes with the same key share chunks, a node with another key is refused; bundles import with the same key and are refused, with a message, without it; lookup by content works with keyed addresses | PASS | test-databases.log |
| A 50,000-chunk context (the default limit) round-trips as one record — SQLite, PostgreSQL 18, MariaDB 11.8, Redis 8 | PASS | test-databases.log |
| Lookup over 20,000 contexts: 128-198 ms with one streaming pass | PASS | lookup-scale.md |
| Related contexts: paragraph chunks align across documents with different surroundings; a never-stored context as the query returns every stored context sharing a paragraph, with content; related contexts of stored ones exclude themselves; a context stored with the earlier text strategy is still found — SQLite, PostgreSQL 18, MariaDB 11.8, Redis 8 | PASS | test-databases.log |
| Backend contract, shared and per-namespace layouts: SQLite | PASS | test-databases.log |
| Backend contract: PostgreSQL 18.7 | PASS | test-databases.log |
| Backend contract: MariaDB 11.8.6 (MySQL protocol) | PASS | test-databases.log |
| Backend contract: Redis 8.0.5 | PASS | test-databases.log |
| 16 concurrent writers × 5 replacements of one context: SQLite, PostgreSQL, MariaDB, Redis | PASS | test-databases.log |
| HTTP API end to end: auth roles, range, ETag, dedup, listing, restart (same node id, chunks, addresses, bytes), second node fetching and replicating chunks, delete, GC keeping shared chunks | PASS | test-databases.log |
| HTTP and HTTPS together, redirect, readiness, metrics; size and chunk limits | PASS | test-databases.log |
| Network allow list: IPs, CIDR, IPv6, host names (re-resolved, kept on DNS failure), trusted proxies, forged X-Forwarded-For ignored, refusal at the connection | PASS | test-databases.log |
| Moving storage: bundle export, import into a node with another mapping database (PostgreSQL 18 in the database run, SQLite otherwise), same addresses and bytes, tampered bundle refused, re-import adds no chunk, offline export, data directory copied to a new location keeps the node id | PASS | test-databases.log |
| Every test under the race detector, with the real databases | PASS | race.log |
| Real binary: init, serve, CLI put/get/ls/rm/gc, process restart keeps node id, chunk files, addresses and bytes; CLI export through the API and offline import into a second installation with its own data directory and mapping database | PASS | smoke-linux.log |
| Relative SQLite paths resolve against the configuration's directory (0.1.0 resolved them against the working directory, so the 0.1.0 smoke run's two installations shared one mapping file) | PASS | test-databases.log |
| Cross-builds: linux, darwin, windows × amd64, arm64 (no C compiler) | PASS | cross-build.log |
| Build without drivers (tags), refusal of a left-out kind | PASS | — |
| Driver version change (`scripts/drivers.sh set`), `driver_version` refusal | PASS | — |
| Helm lint and render; rendered configuration passes `ctxvault check`; refusal of several replicas on SQLite | PASS | — |
| Backend contract: Oracle, SQL Server, MongoDB, Cassandra/ScyllaDB, DynamoDB, Elasticsearch/OpenSearch | NOT RUN | no server available here |
| Container image build and Compose | NOT RUN | no container runtime here |
| Running on macOS and Windows | NOT RUN | cross-built only |
| Helm install on a cluster | NOT RUN | rendered only |

The manual CI workflow (`.github/workflows/ci.yml`) runs the contract tests
against PostgreSQL, MySQL 8.4, Redis and MongoDB service containers when it
is started from the Actions tab.
