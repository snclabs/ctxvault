# Operations

## What must persist

The node keeps **only chunks under their addresses** (and its node id) in
`storage.data_dir`; the combined address maps live in the mapping database,
never in the chunk store. A SQLite mapping file inside `data_dir` is refused
by `ctxvault check`; the defaults put it in `mapping/` (binary) or
`/var/lib/ctxvault-mapping` (container, Helm), each on its own volume.

| What | Where | Lost means |
|---|---|---|
| Chunk files | `storage.data_dir/chunks` | Contexts written by this node cannot be read (unless another node replicated them) |
| Node id | `storage.data_dir/node.id` (or `node.id`) | The mapping still names the old id; peers cannot find this node's chunks |
| Mapping | your database(s) | Contexts cannot be found by id |

Containers and Kubernetes: mount a persistent volume at `/var/lib/ctxvault`
(the Helm chart's StatefulSet does). A restart keeps chunks, addresses and the
node id; this is covered by `TestStoreReadRestartAndPeers`.

## Moving to another machine

Two ways, depending on whether the mapping database moves too.

**Same mapping database, new machine: copy the data directory.** Stop the
server, copy `storage.data_dir` (chunk files and `node.id`) to the new
machine, start CtxVault there with the same mapping configuration. The node
id travels with the directory, so every context it wrote is found where the
mapping says; the node registers its new URL on start. Chunk files never
change after they are written, so `rsync` while the server runs, followed by
a final `rsync` after it stops, keeps the pause short.

**Anything to anything: a bundle.** A bundle (`.cvb`, gzip-compressed tar)
holds the chunks under their addresses and the address map of every context:

```bash
ctxvault export --out vault.cvb                     # through the API, admin token
ctxvault export --out team.cvb --namespace team     # some namespaces only
ctxvault export --config ctxvault.yaml --out vault.cvb   # server stopped: read files and database directly

ctxvault import --in vault.cvb                      # on the new machine, through its API
ctxvault import --config ctxvault.yaml --in vault.cvb    # or directly, before its server starts
```

With keyed addresses (`storage.address_key`) the target needs the same key
as the source: copy the key file along with the bundle or the data
directory. An import under another key is refused with a message saying so.

On import every chunk is checked against its address, and every context
against its root address, before its address map is recorded; a damaged
bundle is refused (chunks it had already stored stay unreferenced and are
removed by garbage collection). Contexts become contexts of the importing node, with the same
addresses and a newer version, and are written to that node's mapping
databases, which may be of another kind (export from PostgreSQL, import into
Oracle). Importing the same bundle again adds no chunk. API:
`GET /v1/admin/export?namespace=…`, `POST /v1/admin/import`.

## Introducing or changing the address key

Keyed addresses can be turned on, or the key changed, after data exists.

1. Set the new key as `storage.address_key`. When replacing a key, list the
   old one in `storage.previous_address_keys` (or `previous_address_key_files`).
   Restart. Everything stays readable: plain addresses always verify, and
   addresses under a previous key verify with that key.
2. `ctxvault readdress` shows how many contexts need it;
   `ctxvault readdress --apply` stores each chunk again under its new
   address, recomputes the sentence marks, and writes each context's map
   with a new version. With several nodes, run it on one node that can reach
   the others; it becomes the node of the rewritten contexts.
3. Run garbage collection (`ctxvault gc --apply`, after `gc.grace`): the
   chunks under the old addresses are unreferenced now and are removed.
4. Remove the old key from `previous_address_keys`.

A bundle made under another key imports the same way: list the source key as
a previous key on the target and the import converts the addresses.

## Backup and restore

A bundle (see above) is also a complete backup of the selected namespaces in
one file. For a backup of the whole node:

1. Back up the mapping database with its usual tools.
2. Copy `data_dir` (files are immutable once written; `rsync` or volume
   snapshots work while the server runs).
3. Restore both. Chunks referenced by the restored mapping are read back and
   verified against their addresses.

Restoring an older mapping than the chunk store is safe: extra chunks are
removed by garbage collection after the grace period.

## Garbage collection

Deleting or replacing a context removes its mapping; its chunks stay until a
collection finds no context in **any** configured database referencing them
and they are older than `gc.grace` (default 1h, which protects writes in
progress). If any database cannot list its references, the collection stops
without removing anything.

```bash
ctxvault gc            # dry run: what would be removed
ctxvault gc --apply    # remove
```

or `gc.interval: 6h` to run it periodically. With several nodes, run it on
every node (each collects its own chunk store).

## Several nodes

Nodes share the mapping database and keep their own chunk store. A context
records the node that wrote it; another node that is asked for it fetches the
chunks from that node (`GET /v1/chunks/{address}` with `peers.token`), checks
each against its address and, with `peers.replicate_on_read`, keeps a copy.
Set `node.advertise_url` to an address the other nodes can reach (the Helm
chart uses the pod's stable DNS name).

## Monitoring

`GET /metrics` (read role): `ctxvault_http_requests_total{route,code}`,
`ctxvault_http_request_seconds`, `ctxvault_backend_ops_total{backend,op,outcome}`,
`ctxvault_backend_op_seconds`, `ctxvault_chunks_written_total{result=new|dedup}`,
`ctxvault_peer_fetch_total{outcome}`, `ctxvault_gc_removed_total`,
`ctxvault_chunks_stored`, `ctxvault_chunk_store_bytes`, `ctxvault_put_seconds`.

`/healthz` is liveness; `/readyz` reports the databases the write policy
needs. Logs are JSON lines on standard error, one per request.

## Upgrades

Replace the binary or image and restart. The schema version is recorded in
each database; a newer CtxVault reads older schemas, and an older CtxVault
refuses a database written by a newer schema instead of damaging it.
