# Changelog

All notable changes are listed here. Versions follow semantic versioning;
the HTTP API, database schema, chunk format and configuration format carry
their own version numbers (`GET /v1/version`).

## 0.2.0 — 2026-12-19

- **Each context is one record in the mapping database.** The head fields and
  the whole ordered address list, combined into one value (the chunk map:
  SHA-256 digests and sizes, `cvm1:` + base64url in text columns, binary
  where the database has a binary type), are written and read as a single
  row, document, hash, item or index document. SQL no longer keeps a table of
  chunk rows; DynamoDB no longer splits the list over several items; Redis
  keeps one hash per context.
- Sentence marks: a fingerprint per sentence travels in each text context's
  address map, so one shared sentence relates two contexts; results carry
  `matched_sentences` and `shared_sentences`.
- The address key can be introduced or changed after data exists
  (`storage.previous_address_keys`, `ctxvault readdress`,
  `POST /v1/admin/readdress`); bundle imports convert addresses.
- DynamoDB holds maps larger than one item (50,000 chunks) in continuation
  items. Cassandra no longer batches the large row (servers refuse batches
  over 50 KB). Search engines refresh namespace documents at once.
- `lookup.cache_ttl`: lookups from memory (20,000 contexts in about 10 ms).
- Keyed addresses (`storage.address_key`, `cvk_…`): HMAC-SHA256 under a
  secret key, so addresses in a mapping database cannot confirm a guessed
  chunk. Plain addresses stay readable; nodes and bundle imports need the
  same key, and say so when they do not have it. `ctxvault init` and the
  Helm chart (`storage.addressKey.existingSecret`) set it up.
- Lookups read each namespace in one streaming pass on SQL databases, Redis
  and MongoDB (20,000 contexts in about 130-200 ms), and with 16 requests in
  flight elsewhere.
- `limits.max_chunks` defaults to 50,000.
- Paragraph chunking, now the default for text (`auto`): one chunk per
  paragraph's text, with the whitespace between paragraphs in separate
  chunks, so the same paragraph has the same address in every context,
  first or last, followed by one blank line or several. Over-long
  paragraphs are split at sentence ends. Whitespace-only chunks are ignored
  when looking for related contexts.
- Contexts in, contexts out: querying with a context looks up its addresses
  under every strategy (paragraph, text, cdc) so contexts stored either way
  are found; `GET /v1/contexts/{ns}/{id}/related` and `ctxvault related`
  return every other context related to a stored one, with content.
- Lookup by address with any-overlap semantics: `POST /v1/lookup` (by
  addresses, or by content split as on store), `GET /v1/chunks/{address}/contexts`
  and `ctxvault lookup` return every context whose address map shares at
  least one queried address — the contexts themselves, content included,
  streamed one by one — with the shared addresses.
- The chunk store holds only chunks under their addresses (and the node id):
  a SQLite mapping file inside `storage.data_dir` is refused, and the
  defaults keep it on a separate path and volume (`mapping/`,
  `/var/lib/ctxvault-mapping`).
- A relative SQLite path is resolved against the configuration file's
  directory, like every other path (0.1.0 used the working directory).
- Database schema 2. A database written by 0.1.0 (schema 1) is refused with
  a clear message: export it with 0.1.0 and import it with 0.2.0, or use
  another prefix.

## 0.1.0 — 2026-12-19

First release.

- Chunking: text (paragraph and sentence boundaries), content-defined (cdc)
  and fixed-size strategies, lossless, chosen automatically by content.
- Local chunk store: SHA-256 content addresses, atomic writes, deduplication,
  optional deflate, disk quota, verification on every read.
- Mapping databases: PostgreSQL, MySQL/MariaDB, Oracle, SQL Server, SQLite,
  Redis (standalone, cluster, sentinel), MongoDB, Cassandra/ScyllaDB,
  DynamoDB, Elasticsearch/OpenSearch; names per database from templates,
  shared or per-namespace layout, automatic creation, refusal of foreign
  objects and newer schemas; newest-version-wins writes.
- Write policies `all`, `primary`, `any`; several databases at once.
- Moving storage: `ctxvault export` / `import` and `/v1/admin/export`,
  `/v1/admin/import` carry chunks and address maps in one verified bundle,
  to another machine and another kind of mapping database; copying the data
  directory moves a node as it is (the node id travels with it).
- Network allow list (`server.access`): IP addresses, CIDR ranges and host
  names (re-resolved), trusted proxies for `X-Forwarded-For`, refusal at the
  connection when health checks are not exempt.
- HTTP and HTTPS (TLS 1.2/1.3, client certificates, certificate reload),
  bearer tokens with read/write/admin roles, range reads and ETags.
- Several nodes: chunks fetched from the writing node by address, verified,
  optionally kept locally; stable node ids across restarts.
- Garbage collection across all mapping databases with a grace period.
- Driver versions selectable (`scripts/drivers.sh`, `DRIVER_VERSIONS` build
  argument), required with `driver_version`, drivers excludable with build tags.
- Packaging: Docker image, Compose with a profile per database, Helm chart,
  systemd, launchd and Windows scheduled task; builds for Linux, macOS and
  Windows on amd64 and arm64.
