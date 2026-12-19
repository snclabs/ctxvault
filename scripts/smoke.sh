#!/bin/sh
# End-to-end check with the real binary: init, serve, store and read with the
# CLI, stop the server, start it again on the same directory, and check that
# the node id, the chunk addresses and the bytes are unchanged.
#
#   sh scripts/smoke.sh            (builds dist/host first)
set -eu
ROOT=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
cd "$ROOT"
sh scripts/build.sh >/dev/null
BIN=$ROOT/dist/host/ctxvault
WORK=$(mktemp -d)
PID=""
stop() {
	if [ -n "$PID" ]; then
		kill "$PID" 2>/dev/null || true
		wait "$PID" 2>/dev/null || true
		PID=""
	fi
}
trap 'stop; rm -rf "$WORK"' EXIT INT TERM
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')

"$BIN" init --dir "$WORK/vault" >/dev/null
sed "s/127.0.0.1:8080/127.0.0.1:$port/" "$WORK/vault/ctxvault.yaml" >"$WORK/vault/c.yaml"
CFG=$WORK/vault/c.yaml
"$BIN" check --config "$CFG" --connect >/dev/null
export CTXVAULT_URL="http://127.0.0.1:$port"
export CTXVAULT_TOKEN
CTXVAULT_TOKEN=$(cat "$WORK/vault/secrets/app.token")

start() {
	"$BIN" serve --config "$CFG" 2>>"$WORK/server.log" &
	PID=$!
	i=0
	until "$BIN" health >/dev/null 2>&1; do
		i=$((i + 1))
		[ "$i" -lt 100 ] || { echo "server did not start" >&2; tail -5 "$WORK/server.log" >&2; exit 1; }
		sleep 0.1
	done
}
check() {
	if [ "$1" = "$2" ]; then echo "ok    $3"; else echo "FAIL  $3 ($1 != $2)"; exit 1; fi
}

start
python3 -c '
import sys
paras = ["Paragraph %d. 컨텍스트 조각은 주소로 저장되고 재시작 후에도 유지된다. The address is the SHA-256 of the chunk." % i for i in range(1500)]
sys.stdout.write("\n\n".join(paras))' >"$WORK/input.md"
"$BIN" put default smoke --file "$WORK/input.md" --label source=smoke >"$WORK/put.json"
"$BIN" get default smoke --out "$WORK/out1.md"
check "$(cmp -s "$WORK/input.md" "$WORK/out1.md" && echo same)" same "stored bytes read back unchanged"
"$BIN" manifest default smoke >"$WORK/m1.json"
node1=$(cat "$WORK/vault/data/node.id")
chunks1=$(find "$WORK/vault/data/chunks" -type f | wc -l)

stop
start
"$BIN" manifest default smoke >"$WORK/m2.json"
"$BIN" get default smoke --out "$WORK/out2.md"
check "$(cat "$WORK/vault/data/node.id")" "$node1" "node id unchanged after restart"
check "$(find "$WORK/vault/data/chunks" -type f | wc -l)" "$chunks1" "chunk files unchanged after restart ($chunks1)"
check "$(python3 -c 'import json,sys; a=json.load(open(sys.argv[1])); b=json.load(open(sys.argv[2])); print(a["refs"]==b["refs"] and a["root"]==b["root"])' "$WORK/m1.json" "$WORK/m2.json")" True "addresses unchanged after restart"
check "$(cmp -s "$WORK/input.md" "$WORK/out2.md" && echo same)" same "bytes unchanged after restart"
"$BIN" put default smoke-copy --file "$WORK/input.md" >"$WORK/put2.json"
check "$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["new_chunks"])' "$WORK/put2.json")" 0 "a second copy adds no chunk"
"$BIN" ls default | python3 -c 'import json,sys; print(",".join(c["id"] for c in json.load(sys.stdin)["contexts"]))' >"$WORK/ls.txt"
check "$(cat "$WORK/ls.txt")" "smoke,smoke-copy" "listing"
"$BIN" lookup --file "$WORK/input.md" >"$WORK/lookup.json"
check "$(python3 -c 'import json,sys; print(",".join(sorted(m["id"] for m in json.load(open(sys.argv[1]))["matches"])))' "$WORK/lookup.json")" "smoke,smoke-copy" "lookup by content finds every context sharing an address"
first=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["refs"][7]["address"])' "$WORK/m1.json")
"$BIN" lookup --address "$first" --namespace default >"$WORK/lookup2.json"
check "$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["count"])' "$WORK/lookup2.json")" 2 "lookup by one address"
"$BIN" related default smoke >"$WORK/related.json"
check "$(python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); print(",".join(m["id"] for m in r["matches"]), all("content" in m for m in r["matches"]))' "$WORK/related.json")" "smoke-copy True" "related contexts of a stored context, with content"
"$BIN" rm default smoke-copy >/dev/null
CTXVAULT_TOKEN=$(cat "$WORK/vault/secrets/admin.token") "$BIN" gc >"$WORK/gc.json"
check "$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["removed"])' "$WORK/gc.json")" 0 "gc keeps chunks still used by another context"

# Move to another machine: export through the API, import offline into a
# second installation (its own data directory, mapping database and node).
CTXVAULT_TOKEN=$(cat "$WORK/vault/secrets/admin.token") "$BIN" export --out "$WORK/move.cvb" >/dev/null
stop
"$BIN" init --dir "$WORK/vault2" >/dev/null
sed "s/127.0.0.1:8080/127.0.0.1:$port/" "$WORK/vault2/ctxvault.yaml" >"$WORK/vault2/c.yaml"
# Its own, different address key: the keyed bundle is refused.
if "$BIN" import --config "$WORK/vault2/c.yaml" --in "$WORK/move.cvb" >/dev/null 2>"$WORK/import-err.txt"; then
	echo "FAIL  a bundle with keyed addresses was imported under another key"; exit 1
fi
check "$(grep -c 'address_key' "$WORK/import-err.txt")" 1 "import under another address key is refused with a message"
# Moving storage means moving the key with it.
cp "$WORK/vault/secrets/address.key" "$WORK/vault2/secrets/address.key"
"$BIN" import --config "$WORK/vault2/c.yaml" --in "$WORK/move.cvb" >"$WORK/import.json"
check "$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["contexts"])' "$WORK/import.json")" 1 "offline import of the exported bundle"
CFG=$WORK/vault2/c.yaml
CTXVAULT_TOKEN=$(cat "$WORK/vault2/secrets/app.token")
start
"$BIN" get default smoke --out "$WORK/out3.md"
check "$(cmp -s "$WORK/input.md" "$WORK/out3.md" && echo same)" same "bytes served by the new installation"
"$BIN" manifest default smoke >"$WORK/m3.json"
check "$(python3 -c 'import json,sys; a=json.load(open(sys.argv[1])); b=json.load(open(sys.argv[2])); print(a["refs"]==b["refs"] and a["node"]!=b["node"])' "$WORK/m1.json" "$WORK/m3.json")" True "same addresses, now owned by the new node"
stop
echo "smoke: all checks passed"
