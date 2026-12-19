#!/bin/sh
# Starts throw-away database servers from local binaries, runs the test
# suite against them, and stops them again. Each server is optional: set the
# variable for the ones you have.
#
#   PG_BINDIR=/usr/lib/postgresql/18/bin      (initdb, postgres)
#   MARIADB_BASEDIR=/usr                      (sbin/mariadbd, bin/mariadb-install-db, bin/mariadb)
#   REDIS_SERVER=/usr/bin/redis-server
#
# Servers that are not given are reported as NOT RUN by the tests. DSNs for
# servers that are already running elsewhere can be passed directly with
# CTXVAULT_TEST_<KIND>_DSN (see internal/app/contract_test.go).
set -eu
ROOT=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
WORK=$(mktemp -d)
PIDS=""
cleanup() {
	for p in $PIDS; do kill "$p" 2>/dev/null || true; done
	for p in $PIDS; do wait "$p" 2>/dev/null || true; done
	rm -rf "$WORK"
}
trap cleanup EXIT INT TERM
free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'; }
wait_port() { # host port seconds
	i=0
	until python3 -c "import socket,sys; socket.create_connection(('$1', $2), 1)" 2>/dev/null; do
		i=$((i + 1)); [ "$i" -lt "$(($3 * 10))" ] || { echo "server on port $2 did not start" >&2; return 1; }
		sleep 0.1
	done
}

if [ -n "${PG_BINDIR:-}" ]; then
	port=$(free_port)
	"$PG_BINDIR/initdb" -D "$WORK/pg" -U ctxvault --auth=trust >"$WORK/pg-init.log" 2>&1
	"$PG_BINDIR/postgres" -D "$WORK/pg" -p "$port" -k "$WORK" -c listen_addresses=127.0.0.1 >"$WORK/pg.log" 2>&1 &
	PIDS="$PIDS $!"
	wait_port 127.0.0.1 "$port" 30
	sleep 0.5
	export CTXVAULT_TEST_POSTGRES_DSN="postgres://ctxvault@127.0.0.1:$port/postgres?sslmode=disable"
	echo "postgres on $port"
fi

if [ -n "${MARIADB_BASEDIR:-}" ]; then
	port=$(free_port)
	"$MARIADB_BASEDIR/bin/mariadb-install-db" --no-defaults --basedir="$MARIADB_BASEDIR" --datadir="$WORK/maria" \
		--auth-root-authentication-method=normal >"$WORK/maria-init.log" 2>&1
	"$MARIADB_BASEDIR/sbin/mariadbd" --no-defaults --basedir="$MARIADB_BASEDIR" --datadir="$WORK/maria" --port="$port" \
		--bind-address=127.0.0.1 --socket="$WORK/maria.sock" --pid-file="$WORK/maria.pid" --skip-grant-tables >"$WORK/maria.log" 2>&1 &
	PIDS="$PIDS $!"
	wait_port 127.0.0.1 "$port" 60
	"$MARIADB_BASEDIR/bin/mariadb" --no-defaults -uroot -h127.0.0.1 -P"$port" -e 'CREATE DATABASE IF NOT EXISTS ctxvault'
	export CTXVAULT_TEST_MYSQL_DSN="mysql://root@127.0.0.1:$port/ctxvault"
	echo "mariadb on $port"
fi

if [ -n "${REDIS_SERVER:-}" ]; then
	port=$(free_port)
	"$REDIS_SERVER" --port "$port" --bind 127.0.0.1 --save "" --appendonly no --dir "$WORK" >"$WORK/redis.log" 2>&1 &
	PIDS="$PIDS $!"
	wait_port 127.0.0.1 "$port" 10
	export CTXVAULT_TEST_REDIS_DSN="redis://127.0.0.1:$port/0"
	echo "redis on $port"
fi

cd "$ROOT"
go test -count=1 "$@" ./...
