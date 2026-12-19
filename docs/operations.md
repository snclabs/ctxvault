# Operations

## What must persist

| What | Where | Lost means |
|---|---|---|
| Chunk files | `storage.data_dir/chunks` | Contexts written by this node cannot be read (unless another node replicated them) |
| Node id | `storage.data_dir/node.id` (or `node.id`) | The mapping still names the old id; peers cannot find this node's chunks |
| Mapping | your database(s) | Contexts cannot be found by id |

Containers and Kubernetes: mount a persistent volume at `/var/lib/ctxvault`
(the Helm chart's StatefulSet does). A restart keeps chunks, addresses and the
node id; this is covered by `TestStoreReadRestartAndPeers`.

## Backup and restore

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
