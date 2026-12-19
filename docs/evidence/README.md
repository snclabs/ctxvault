# Verification record — 0.2.0

"PASS" means the check ran and passed; what did not run is listed at the end
and nothing is claimed about it.

## Local run

Linux x86-64 (Ubuntu 26.04, Go 1.27.5), 2026-12-19, with PostgreSQL 18.7,
MariaDB 11.8.6 and Redis 8.0.5 started by `scripts/test-databases.sh`.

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
| In-process emulations of the DynamoDB and Elasticsearch APIs (item size limit, conditions, paged scans; strict mappings, external versions, refresh visibility) run the contract when no real server is given | PASS | test-databases.log |
| Sentence marks: contexts sharing one sentence and no paragraph are related, with the shared sentence named; layout does not change a mark; off when disabled | PASS | test-databases.log |
| Address key introduced after data exists, rotated, old key dropped (`readdress`), old chunks collected; bundle from another key converted on import | PASS | test-databases.log |
| Lookup cache: served from memory, own writes, replacements and deletes visible at once | PASS | test-databases.log |

## Real servers and environments (manual CI)

Run [50471725451](https://github.com/snclabs/ctxvault/actions/runs/50471725451)
of `.github/workflows/ci.yml` on commit `c2b84d9`, 2026-12-19, GitHub-hosted
runners. Every job passed. The first run (50470760781) had failed on Oracle
(an empty first list page: Oracle treats an empty string as NULL) and on one
Windows-only test expectation; both were fixed before this run.

| Job | What ran | Result |
|---|---|---|
| PostgreSQL 17, MySQL 8.4, MariaDB 11.8 | contract, concurrency, lookup and related-context tests against the container | PASS |
| Oracle Database 23ai Free | the same | PASS |
| SQL Server 2022 | the same | PASS |
| Redis 8, Valkey 8 | the same (standalone) | PASS |
| MongoDB 8.0 | the same | PASS |
| Cassandra 5.0, ScyllaDB 6.2 | the same | PASS |
| Elasticsearch 8.17, OpenSearch 2 | the same | PASS |
| DynamoDB Local | the same, including maps continued over several 400 KB items | PASS |
| container image and compose | image build; run as uid 65532; store, replace the container, read back from the volumes; health check; graceful stop; Compose with a PostgreSQL mapping database, whose dump does not contain the stored text and holds one row for the context | PASS |
| helm chart on a kind cluster | chart install; store; delete the pod; read back from the persistent volume with the same node id | PASS |
| test (ubuntu-latest) | gofmt, vet, tests, race detector, smoke, six cross-builds | PASS |
| test (macos-latest) | vet, tests, race detector, smoke with the real binary | PASS |
| test (windows-latest) | vet, tests | PASS |

## Not run

| Check | Why |
|---|---|
| Redis cluster and sentinel modes; MySQL-, PostgreSQL-, MongoDB-compatible products other than those above | no such server was started |
| Amazon DynamoDB itself, Amazon OpenSearch, managed cloud databases | DynamoDB Local and self-hosted containers only |
| The smoke script and the service scripts on Windows; launchd and systemd units | tests ran on Windows; the scripts were not executed |
| Multi-replica Helm install with a shared database | one replica with the SQLite mapping was installed |

The workflow runs only when it is started by hand (Actions > ci > Run
workflow).
