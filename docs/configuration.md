# Configuration

`ctxvault init --dir DIR` writes a commented `ctxvault.yaml` and tokens;
`ctxvault check --config FILE [--connect]` reports every problem at once and,
with `--connect`, opens the databases and creates what is missing.

## Overrides

Every setting can be set by an environment variable: `CTXVAULT_` and the path
in upper case with `__` between levels. List items take their index.

```bash
CTXVAULT_SERVER__HTTPS__LISTEN=":8443"
CTXVAULT_LIMITS__MAX_BODY_BYTES=256MiB
CTXVAULT_MAPPING__BACKENDS__0__KIND=postgres
CTXVAULT_MAPPING__BACKENDS__0__DSN=postgres://…
```

Unknown keys in the file are refused, so a misspelling is reported instead of
ignored. Sizes accept `512KiB`, `64MiB`, `2GB` or bytes; durations `500ms`,
`10s`, `1h` or seconds. Secrets can be given inline, as `*_env` (an
environment variable) or `*_file` (a file, relative to the configuration).

## Reference

| Setting | Default | |
|---|---|---|
| `node.id` | kept in `<data_dir>/node.id` | Identity of this node in the mapping databases; generated once and reused on every start |
| `node.advertise_url` | the bound HTTPS or HTTP address | How other nodes reach this one to fetch chunks |
| `server.access.allow` | `[]` (any address) | Client IP addresses, CIDR ranges and host names allowed to use the server; everything else gets 403, before authentication |
| `server.access.trusted_proxies` | `[]` | IPs or CIDR ranges of reverse proxies; only for them is `X-Forwarded-For` used to find the client |
| `server.access.refresh` | 60s | Host names on the list are resolved again at this interval; a failed lookup keeps the previous addresses |
| `server.access.health_from_anywhere` | `true` | `/healthz` and `/readyz` answer any address (for probes). When `false` and no proxy is trusted, other addresses are refused at the connection, before the TLS handshake |
| `server.http.listen` | `127.0.0.1:8080` | `""` turns plain HTTP off |
| `server.https.listen` | `""` | e.g. `:8443`; needs `cert_file` and `key_file` |
| `server.https.client_ca_file` | `""` | Require client certificates signed by this CA |
| `server.https.min_version` | `1.2` | `1.2` or `1.3` |
| `server.redirect_http_to_https` | `false` | Plain HTTP answers health checks and redirects the rest |
| `server.read_timeout` / `write_timeout` / `idle_timeout` | 60s / 120s / 120s | |
| `server.shutdown_timeout` | 30s | Requests in progress may finish within this |
| `auth.required` | `true` | Off only for closed test setups |
| `auth.tokens[]` | — | `name`, `role` (read, write, admin), `token` / `token_env` / `token_file`; 16+ characters |
| `storage.data_dir` | `data` | Chunk files named by their addresses, nothing else. **Keep it on persistent storage.** A SQLite mapping file may not be inside it |
| `storage.max_bytes` | 0 (no limit) | Disk quota for chunks; a full store answers 507 |
| `storage.compression` | `auto` | `auto` keeps deflate when it saves ≥ 1/8; `none`; `deflate` |
| `storage.sync` | `true` | fsync files and directories |
| `storage.address_key` / `_env` / `_file` | — | Keyed addresses and marks (HMAC-SHA256). 32+ characters; the same on every node that shares contexts |
| `storage.previous_address_keys` / `previous_address_key_files` | `[]` | Earlier keys: chunks addressed with them stay readable, so the key can be changed (`ctxvault readdress`) and bundles made under them can be imported |
| `chunking.strategy` | `auto` | `auto` (paragraph for text, cdc for other bytes), `paragraph`, `text`, `cdc`, `fixed`. With `paragraph` each paragraph's text is a chunk and the whitespace between paragraphs another (shared by all contexts, stored once), so a context has about twice as many chunk entries as paragraphs; mind `limits.max_chunks` |
| `chunking.min` / `target` / `max` | per strategy | paragraph: one chunk per paragraph, paragraphs over 16 KiB split near 4 KiB; text 512 B / 4 KiB / 16 KiB; cdc 2 / 8 / 64 KiB; fixed 8 KiB |
| `chunking.allow_client_override` | `true` | Clients may pass `strategy`, `min`, `target`, `max` |
| `chunking.sentence_marks` | `true` | Store a 64-bit fingerprint per sentence with each text context (in its address map), so contexts that share one sentence are related |
| `chunking.mark_min_chars` | 12 | Sentences shorter than this get no mark (greetings and the like would relate everything) |
| `limits.max_body_bytes` | 64MiB | Largest context |
| `limits.max_chunks` | 50000 | Most chunks in one context. 50,000 chunks make a 2.4 MB address map, which every kind holds except DynamoDB (about 10,800 per item; a larger context is refused there with a message) |
| `limits.max_concurrent_requests` | 256 | More wait up to 2 s, then 503 |
| `limits.max_list` | 1000 | Largest list page |
| `limits.max_marks` | 20000 | Most sentence marks kept per context (160 KB); a context with more sentences keeps the smallest marks, a sample that still relates contexts sharing many sentences. 0 = no limit |
| `lookup.cache_ttl` | 0 (off) | Keep the address maps read for lookups in memory this long, never on disk. This node's own writes and deletes update them at once; other nodes' writes appear when it expires |
| `mapping.write_policy` | `all` | `all`, `primary` (first database), `any` |
| `mapping.startup_wait` | 60s | Keep retrying unreachable databases at start |
| `mapping.backends[]` | — | See below |
| `peers.token` / `token_env` / `token_file` | — | Token sent to other nodes (read role is enough) |
| `peers.ca_file` | — | CA for other nodes' HTTPS |
| `peers.timeout` | 30s | |
| `peers.replicate_on_read` | `true` | Keep a local copy of fetched chunks |
| `gc.interval` | 0 (on request only) | e.g. `6h` |
| `gc.grace` | 1h | Never remove chunks younger than this (≥ 1m) |
| `log.level` / `log.format` | `info` / `json` | |

### `mapping.backends[]`

| Setting | Default | |
|---|---|---|
| `name` | `<kind><index>` | |
| `kind` | — | See [databases.md](databases.md); aliases such as `mariadb`, `valkey`, `opensearch` work |
| `dsn` / `dsn_env` / `dsn_file` | — | Connection string |
| `prefix` | `ctxvault` | First part of every name |
| `template` | `{prefix}_{object}` | `{prefix}`, `{namespace}`, `{object}` (contexts, index, meta, nodes) |
| `per_namespace` | `false` | Separate tables/collections per namespace, created on first use |
| `auto_create` | `true` | Create missing schemas, tables, indexes, collections, keyspaces, keys |
| `schema` | `""` | SQL schema (PostgreSQL, SQL Server, Oracle owner, MySQL database), MongoDB database, Cassandra keyspace |
| `options` | — | Kind-specific, see [databases.md](databases.md) |
| `timeout` | 10s | Per operation |
| `max_open` / `max_idle` / `conn_lifetime` | driver default | Connection pool |
| `tls` | off | `enabled`, `ca_file`, `cert_file`, `key_file`, `server_name`, `insecure_skip_verify` |
| `driver_version` | `""` | Refuse to start unless the compiled driver has this version |

Several backends can be listed; each write goes to all of them and the write
policy decides when it counts as stored. Reads use the first backend that
has the context.
