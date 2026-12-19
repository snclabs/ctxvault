# Mapping databases

What CtxVault writes is the same everywhere: for each context a **head**
(namespace, id, version, root address, size, chunk count, content type,
strategy, node, labels, times) and the **ordered chunk list** (address,
offset, size). Chunk bytes are never written to a database.

Every write carries a version (microseconds, increasing). A database keeps the
newest version of a context: an older write that arrives late is not applied
(reported as `superseded`). Each kind enforces this with what it has: a
conditional update in a transaction (SQL), one server-side script (Redis), a
filtered replace (MongoDB), write timestamps (Cassandra), a condition
expression (DynamoDB), external versioning (Elasticsearch/OpenSearch).

Objects that exist under the same name but were not created by CtxVault are
refused. A database written by a newer CtxVault schema is refused.

## SQL: `postgres`, `mysql`, `oracle`, `sqlserver`, `sqlite`

Tables (default names with prefix `ctxvault`):

| Table | Key | Columns |
|---|---|---|
| `ctxvault_contexts` | (ns, ctx_id) | ver, root_addr, total_bytes, chunk_count, content_type, strategy, node_id, labels, created_ms, updated_ms |
| `ctxvault_chunks` | (ns, ctx_id, ver, seq) | addr, off_bytes, size_bytes; index `ctxvault_index` on addr |
| `ctxvault_meta` | k | v (schema version, namespaces) |
| `ctxvault_nodes` | node_id | url, updated_ms |

A write inserts the new chunk rows (in batches: 500 rows, Oracle 100 with
`INSERT ALL`, SQL Server 250 to stay under 2,100 parameters), moves the head
forward only if the stored version is older, and deletes older chunk rows, in
one transaction. Deadlocks, serialization failures and busy errors are retried.

| Kind | DSN | Notes |
|---|---|---|
| `postgres` | `postgres://user:pass@host:5432/db?sslmode=verify-full` | `schema:` creates and uses a schema |
| `mysql` | `mysql://user:pass@host:3306/db?tls=true` or `user:pass@tcp(host:3306)/db` | Key columns are ASCII to fit index limits; InnoDB |
| `oracle` | `oracle://user:pass@host:1521/service` | Upper-case names, ≤ 30 characters; Oracle 12c or later (`FETCH FIRST`) |
| `sqlserver` | `sqlserver://user:pass@host:1433?database=db` | `schema:` creates and uses a schema |
| `sqlite` | a file path | WAL, waits for locks; one server only |

## `redis` (Valkey, KeyDB, Dragonfly)

| Key | Type | |
|---|---|---|
| `ctxvault_contexts:{ns}:<id>` | hash | head |
| `ctxvault_chunks:{ns}:<id>` | string | one line per chunk: `address offset size` |
| `ctxvault_index:{ns}` | sorted set | ids, for listing |
| `ctxvault_meta`, `ctxvault_meta:namespaces` | hash, set | schema version, namespaces |
| `ctxvault_nodes` | hash | node id → JSON |

`{ns}` is a hash tag, so one namespace lives in one cluster slot and a write is
one atomic script. DSN `redis://` or `rediss://` (TLS). `options.mode`:
`standalone` (default), `cluster` (`redis://h1:6379?addr=h2:6379&addr=h3:6379`)
or `sentinel` (with `options.master_name`). Use persistence (AOF) on the
server: the mapping must survive its restart.

## `mongodb`

Collection `ctxvault_contexts`: one document per context, `_id` `"<ns>/<id>"`,
chunk list as `[{a, o, n}]`, unique index on (ns, id) and an index on
`chunks.a`. `ctxvault_meta`, `ctxvault_nodes`. Database: `schema:`, else the
DSN's, else `ctxvault`. A document holds up to about 100,000 chunk entries
(16 MB document limit).

## `cassandra` (ScyllaDB)

Keyspace `schema:` (default `ctxvault`), created with
`options.replication_factor` (SimpleStrategy) or `options.datacenters`
(`dc1:3,dc2:3`, NetworkTopologyStrategy). Tables `ctxvault_contexts` (one row
per context, chunk list as text), `ctxvault_index` (per namespace, for
listing), `ctxvault_meta`, `ctxvault_nodes`. DSN
`cassandra://user:pass@h1,h2:9042/keyspace?consistency=local_quorum&local_dc=dc1`.

## `dynamodb`

Tables `ctxvault_contexts` (`pk`, `sk`) and `ctxvault_meta` (`pk`), created
with on-demand capacity. Chunk lists are stored in pages of 2,000 entries.
DSN `dynamodb://aws?region=eu-west-1` (AWS) or
`dynamodb://key:secret@localhost:8000?region=local&tls=false` (DynamoDB
Local). Credentials: the DSN or `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`,
`AWS_SESSION_TOKEN`. Instance roles are not read automatically.

## `elasticsearch` (OpenSearch)

Indexes `ctxvault_contexts` (strict mapping; the chunk list is kept in
`_source`, not indexed) and `ctxvault_meta`. DSN `https://user:pass@host:9200`;
`options.api_key` for API keys; `options.refresh` (`wait_for` by default, so a
context is listable as soon as it is stored; `false` for bulk loads).

## Running the tests against your servers

```bash
CTXVAULT_TEST_ORACLE_DSN='oracle://system:pw@127.0.0.1:1521/FREEPDB1' \
CTXVAULT_TEST_MONGODB_DSN='mongodb://root:pw@127.0.0.1:27017/?authSource=admin' \
  go test -count=1 -run 'TestBackendContract|TestConcurrentWriters' -v ./internal/app/
```

Kinds: `POSTGRES MYSQL ORACLE SQLSERVER REDIS MONGODB CASSANDRA DYNAMODB ELASTICSEARCH`.
`scripts/test-databases.sh` starts PostgreSQL, MariaDB and Redis from local
binaries and runs everything.
