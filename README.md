# CtxVault

**Context chunk store with address mapping in the database you already run.**

[Website](https://snclabs.github.io/ctxvault/) · [한국어](README.ko.md)

CtxVault splits a context (a prompt, a document, a conversation log, any
bytes) into chunks, keeps every chunk on the local disk under its content
address, and writes only the **addresses** to your database — combined into
**one record per context** (the head and the whole ordered address list as
one value): Oracle, PostgreSQL, MySQL, MariaDB, SQL Server,
SQLite, Redis, MongoDB, Cassandra, DynamoDB, Elasticsearch and more. Tables,
collections, indexes and keys are named for each database and created when
they are missing. Clients talk to it over HTTP or HTTPS.

![CtxVault architecture](docs/images/architecture.svg)

## Why addresses only

- **Your database stays small and fast.** A row holds a 56-character address,
  not kilobytes of text. Large contexts do not bloat tables, replication or
  backups of the database you already operate.
- **Identical chunks are stored once.** An address is the SHA-256 of the
  bytes, so the same paragraph used by a thousand contexts is one file.
- **Every read is verified.** A chunk is checked against its address before
  it is returned; a damaged file is reported, never served.
- **Restarts change nothing.** Chunk files, addresses and the node identity
  survive a restart; the mapping lives in your database.

![What is stored where](docs/images/storage-flow.svg)

## Where it fits

| Use | What CtxVault does |
|---|---|
| LLM applications that keep long prompts, system instructions or tool output | Stores them once, hands back the exact bytes by id, shares repeated paragraphs between contexts |
| Conversation and agent memory | Each turn or memory block is a context; listing, versioning and deletion by namespace |
| RAG document stores | One chunk per paragraph, so a paragraph has the same address in every document; the database keeps the map, the disk keeps the text |
| Teams with a mandated database (Oracle, SQL Server, …) | Uses that database for the mapping without putting large payloads in it |
| Multi-node deployments | Each node keeps its chunks; nodes fetch missing chunks from each other by address and verify them |

It is a storage layer: it does not embed, rank or search text by meaning.

## Supported databases

| Kind (`kind:`) | Also for | Driver | Verified against a real server |
|---|---|---|---|
| `postgres` | CockroachDB, YugabyteDB, TimescaleDB, AlloyDB, Aurora PostgreSQL | pgx | **PASS** — PostgreSQL 17 and 18 |
| `mysql` | MariaDB, TiDB, Percona, Aurora MySQL | go-sql-driver/mysql | **PASS** — MySQL 8.4, MariaDB 11.8 |
| `oracle` | — | go-ora (pure Go, no client install) | **PASS** — Oracle Database 23ai Free |
| `sqlserver` | Azure SQL | go-mssqldb | **PASS** — SQL Server 2022 |
| `sqlite` | — | modernc.org/sqlite (pure Go) | **PASS** |
| `redis` | Valkey, KeyDB, Dragonfly; standalone, cluster, sentinel | go-redis | **PASS** — Redis 8, Valkey 8 (standalone) |
| `mongodb` | DocumentDB, Cosmos DB (Mongo API), FerretDB | mongo-driver | **PASS** — MongoDB 8.0 |
| `cassandra` | ScyllaDB | gocql | **PASS** — Cassandra 5.0, ScyllaDB 6.2 |
| `dynamodb` | DynamoDB Local | built-in HTTP client (own request signing) | **PASS** — DynamoDB Local (not the AWS service) |
| `elasticsearch` | OpenSearch | built-in HTTP client | **PASS** — Elasticsearch 8.17, OpenSearch 2 |

"PASS" means the backend contract test (`internal/app/contract_test.go`:
auto-create, round trip of a 1,201-chunk context, a 50,000-chunk context
with 20,000 sentence marks, newer/older versions, listing, references,
deletion, node registry, both table layouts), the 16-writer concurrency test
and the lookup and related-context tests ran against a real server of that
kind, started as a container by the manual CI workflow
([docs/evidence](docs/evidence/README.md)). The other products in "Also for"
speak the same protocol but were not run. Run the same tests against your
own server with `CTXVAULT_TEST_<KIND>_DSN=...`
(see [docs/databases.md](docs/databases.md)).

## Quick start

```bash
sh scripts/build.sh                      # or: go build ./cmd/ctxvault
dist/host/ctxvault init --dir ./vault    # config + tokens; mapping in SQLite
dist/host/ctxvault serve --config ./vault/ctxvault.yaml
```

```bash
TOKEN=$(cat vault/secrets/app.token)
curl -H "Authorization: Bearer $TOKEN" -H "Content-Type: text/markdown" \
     -X PUT --data-binary @notes.md http://127.0.0.1:8080/v1/contexts/default/notes
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/v1/contexts/default/notes          # the bytes
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/v1/contexts/default/notes/manifest # the addresses
```

Use another database: `ctxvault init --dir ./vault --kind postgres --dsn 'postgres://…'`,
then `ctxvault check --config ./vault/ctxvault.yaml --connect` creates the
tables and prints their names. Ready-made configurations for every kind are in
[configs/examples](configs/examples).

### Docker, Compose, Kubernetes, services

| | |
|---|---|
| Docker | `docker build -t ctxvault:0.2.0 .` — runs as non-root, chunks on the `/var/lib/ctxvault` volume |
| Compose | [deploy/compose](deploy/compose): CtxVault plus an optional database per profile (`--profile postgres`, `mysql`, `oracle`, `mongodb`, …) |
| Helm | [deploy/helm/ctxvault](deploy/helm/ctxvault): StatefulSet with a volume per replica, stable node ids, HTTPS from a TLS Secret |
| systemd / launchd / Windows | [deploy/systemd](deploy/systemd), [deploy/launchd](deploy/launchd), [deploy/windows](deploy/windows) |

Binaries build for Linux, macOS and Windows on amd64 and arm64 without a C
compiler (`sh scripts/build.sh --all`).

## Database drivers and their versions

Drivers are compiled in. Choose their versions, or leave drivers out:

```bash
sh scripts/drivers.sh list                          # what is in go.mod
sh scripts/drivers.sh versions postgres             # what you can choose
sh scripts/drivers.sh set postgres v5.12.0 redis v9.17.0 && sh scripts/build.sh
ctxvault drivers                                    # what this binary contains
sh scripts/build.sh --tags "no_oracle no_sqlserver" # smaller binary without them
docker build --build-arg DRIVER_VERSIONS="postgres=v5.12.0" .
```

A server can insist on a version: `driver_version: v5.12.0` on a backend makes
it refuse to start with any other. Details: [docs/drivers.md](docs/drivers.md).

## Tables, keys and names

Names come from a template per backend (`{prefix}_{object}` by default, or
`{prefix}_{namespace}_{object}` with `per_namespace: true`) and are cleaned
for each database: Oracle names are upper case and at most 30 characters,
Cassandra 48, PostgreSQL 63, search indexes lower case; long names get a hash
suffix so they stay distinct. With `auto_create: true` (the default) missing
objects are created at start; an object with the same name that CtxVault did
not create is refused rather than written to.

## Find every context that shares an address

Contexts go in as contexts and come out as contexts:

```bash
ctxvault put team policy --file policy.md                 # store a context
ctxvault lookup --file draft.md                           # query with a context: every related context
ctxvault related team policy                              # every context related to a stored one
ctxvault lookup --address cv1_7f3k… --address cv1_m9ad…   # by addresses
```

Text is split one paragraph per chunk, so the same paragraph has the same
address wherever it appears, whatever surrounds it. Each context also
carries a fingerprint per sentence (a *sentence mark*) in its address map, so
**one shared sentence is enough**: the result says which sentences are
shared. `lookup.cache_ttl` serves lookups from memory when there are many
contexts (20,000 in about 10 ms).

`POST /v1/lookup` returns **every** context whose address map contains at
least one of the queried addresses — one shared address is enough — as the
contexts themselves (their content), with the addresses each one shares. `GET /v1/chunks/{address}/contexts` does the same
for a single address.

Inside the node there are only chunks under their addresses; the combined
address maps live only in the mapping database, so a SQLite mapping file
inside the chunk store is refused.

## Move it anywhere

The storage moves with one file. `ctxvault export --out vault.cvb` packs the
chunks under their addresses and the address map of every context;
`ctxvault import --in vault.cvb` on another machine checks every chunk
against its address and records the contexts in that machine's database,
which can be of another kind (PostgreSQL to Oracle, Redis to MongoDB).
Keeping the same database? Copy the data directory: the node id travels with
it. See [docs/operations.md](docs/operations.md#moving-to-another-machine).

## Only the hosts you name

```yaml
server:
  access:
    allow: ["10.20.0.0/16", "10.0.4.21", "app1.corp.internal"]
    trusted_proxies: ["10.0.0.10"]     # your load balancer, if any
```

Requests from any other address are refused with 403 before a token is even
looked at; host names are resolved again every minute. Behind a load balancer
the client address is read from `X-Forwarded-For` only when the connection
comes from a listed proxy, so it cannot be forged. With
`health_from_anywhere: false`, connections from other addresses are closed
before the TLS handshake.

Together with addresses-only mapping this keeps the content private: the
external database never holds the text, and the text is served only to the
hosts you allow.

**Keyed addresses.** With `storage.address_key` (written by `ctxvault init`),
an address is an HMAC-SHA256 of the chunk under that key (`cvk_…`) instead of
a plain SHA-256 (`cv1_…`). Whoever reads the external database cannot
reproduce an address, so cannot confirm a guess about a paragraph by hashing
it. Every node that shares contexts (and every bundle import) needs the same
key. It can be introduced or changed later: `ctxvault readdress --apply`
remakes the addresses of existing contexts, and imports convert bundles made
under a key listed in `storage.previous_address_keys`.

## Limits and safety

`limits.max_body_bytes`, `limits.max_chunks`, `limits.max_concurrent_requests`,
`storage.max_bytes` (disk quota), per-database pool size and timeouts, plus
container, systemd and Kubernetes resource limits. Tokens have roles (read,
write, admin); HTTPS supports TLS 1.2/1.3, client certificates and certificate
replacement without a restart. See [docs/configuration.md](docs/configuration.md)
and [SECURITY.md](SECURITY.md).

## Documentation

[API](docs/api.md) · [Configuration](docs/configuration.md) ·
[Databases](docs/databases.md) · [Drivers](docs/drivers.md) ·
[Operations](docs/operations.md) · [Changelog](CHANGELOG.md)

## Versions

`VERSION` holds the release. The HTTP API (`/v1`), the database schema, the
chunk file format and the configuration format have their own version numbers,
shown by `GET /v1/version`; a database written by a newer schema is refused.

## License

Apache License 2.0. Third-party modules and their licences:
[THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md).
