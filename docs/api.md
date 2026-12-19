# HTTP API (v1)

Every endpoint is served on the plain HTTP listener, the HTTPS listener, or
both. Send `Authorization: Bearer <token>`. Roles: **read** < **write** <
**admin**; a role includes the ones before it.

Names: a namespace is 1-32 characters, a lower-case letter first, then
`a-z 0-9 _`. A context id is 1-128 characters from `A-Z a-z 0-9 . _ : @ ~ -`,
starting with a letter or digit.

## Contexts

| Method and path | Role | Description |
|---|---|---|
| `PUT /v1/contexts/{ns}/{id}` | write | Store the request body as context `id`, replacing any previous version |
| `POST /v1/contexts/{ns}` | write | Store under a new, time-sortable 26-character id |
| `GET /v1/contexts/{ns}/{id}` | read | The exact bytes. `Range: bytes=a-b` gives 206; `If-None-Match: "<root>"` gives 304 |
| `HEAD /v1/contexts/{ns}/{id}` | read | Headers only |
| `GET /v1/contexts/{ns}/{id}/manifest` | read | Head and chunk addresses as JSON |
| `DELETE /v1/contexts/{ns}/{id}` | write | Remove the mapping (chunks are removed later by garbage collection) |
| `GET /v1/contexts/{ns}?after=&limit=` | read | Heads in id order; `next` is present when there may be more |

Store options (query parameters of `PUT`/`POST`):

| Parameter | Meaning |
|---|---|
| `strategy` | `auto`, `text`, `cdc` or `fixed` (when `chunking.allow_client_override` is on) |
| `min`, `target`, `max` | chunk sizes in bytes |
| `label=key=value` | up to 16 labels, repeatable |

The `Content-Type` of the request is stored and returned on `GET`.

Store reply (201):

```json
{
  "manifest": {
    "namespace": "default", "id": "notes", "version": 1734567890123456,
    "root": "cv1_…", "bytes": 7966, "chunks": 2, "content_type": "text/markdown",
    "strategy": "text", "node": "host-1a2b3c4d", "created_ms": 1734567890123, "updated_ms": 1734567890123,
    "refs": [
      {"address": "cv1_7f3k…", "offset": 0, "size": 4096},
      {"address": "cv1_m9ad…", "offset": 4096, "size": 3870}
    ]
  },
  "new_chunks": 2,
  "backends": {"main": "ok"}
}
```

`backends` gives the outcome per mapping database: `ok`, `superseded` (that
database already holds a newer version of this context, which it keeps) or an
error. When the write policy is not met the reply is **502** with
`error.code = mapping_write_failed`, the same per-database details and the
manifest; the chunks are already stored and a retry is safe.

Response headers on `GET`: `ETag` (the root address), `X-Ctxvault-Version`,
`X-Ctxvault-Root`, `X-Ctxvault-Chunks`, `X-Ctxvault-Backend` (which database
answered).

## Lookup by address: any overlap

| Method and path | Role | Description |
|---|---|---|
| `POST /v1/lookup` | read | Every context whose address map shares **at least one** address with the query |
| `POST /v1/lookup?from=content` | read | The same, with a context as the query: it is split the way a stored context would be (`strategy`, `min`, `target`, `max` adjust it) and also with the other strategies (paragraph, text, cdc), so contexts stored either way are found; all those addresses are looked up |
| `GET /v1/contexts/{ns}/{id}/related` | read | Every **other** context sharing at least one address with a stored context, with content |
| `GET /v1/chunks/{address}/contexts` | read | Every context that uses one address |

```json
POST /v1/lookup
{"addresses": ["cv1_…", "cv1_…"], "namespaces": ["team"], "include_refs": false}

200 {"queried": 2, "scanned": 412, "count": 3,
     "matches": [{"namespace": "team", "id": "plan", "version": …, "root": "cv1_…",
                  "matched": ["cv1_…"], "content": "…the whole context…", …}, …]}
```

A context given as the query (`?from=content`) and `…/related` also match
on **sentences**: each text context carries a fingerprint per sentence, so
one shared sentence relates two contexts even when no paragraph is the same.
A match then has `matched_sentences` (how many) and, with content,
`shared_sentences` (the sentences themselves, up to 20); `matched` may be
empty.

One shared address is enough for a context to match, and every matching
context is returned (no paging, no limit). **The result is the contexts
themselves**: each match carries its bytes as `content` (text) or
`content_base64` (other bytes), streamed one context after the other;
`"include_content": false` (or `?include_content=false`) returns only the
list. `matched` lists the shared addresses in the order they appear in that
context; `include_refs` adds the full address list. Without `namespaces` all namespaces are searched. A lookup
reads the address map of every context in the namespaces searched, so its
cost grows with their number; limit the namespaces where you can.

## Chunks

| Method and path | Role | Description |
|---|---|---|
| `GET /v1/chunks/{address}` | read | One chunk held by this node (used by other nodes) |
| `HEAD /v1/chunks/{address}` | read | Whether this node holds it |
| `PUT /v1/chunks` | write | Store one chunk (at most 16 MiB); returns `{address, size, created}` |

## Operations

| Method and path | Role | Description |
|---|---|---|
| `GET /v1/backends` | admin | Each mapping database: reachable or not, and the names of its tables/keys |
| `POST /v1/admin/gc?dry_run=true` | admin | Garbage collection; `dry_run=false` removes |
| `GET /v1/admin/export?namespace=…` | admin | A bundle (`application/gzip`) of the namespaces given (all by default): chunks under their addresses and every context's address map |
| `POST /v1/admin/import` | admin | Read a bundle: chunks verified against their addresses, contexts recorded as this node's (200, or 207 with `failed` entries). Addresses made without a key or under a previous key are converted to this node's (`converted`) |
| `POST /v1/admin/readdress?dry_run=true&namespace=…` | admin | Remake the addresses and sentence marks of contexts stored without the current address key; `dry_run=false` rewrites |
| `GET /v1/nodes` | read | Registered nodes and their URLs |
| `GET /v1/version` | none | Release, contract versions and driver versions |
| `GET /metrics` | read | Prometheus text format |
| `GET /healthz` | none | Liveness |
| `GET /readyz` | none | Readiness: the mapping databases needed by the write policy answer |

## Errors

```json
{"error": {"code": "not_found", "message": "no such context"}}
```

| Status | Codes |
|---|---|
| 400 | `invalid` |
| 401 / 403 | `unauthorized`, `forbidden` |
| 404 | `not_found` |
| 413 | `too_large`, `too_many_chunks` |
| 416 | `bad_range` |
| 502 | `mapping_write_failed`, `chunk_unavailable`, `backend_error` |
| 503 | `busy` (with `Retry-After`) |
| 504 | `timeout` |
| 507 | `store_full` |
