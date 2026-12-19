#!/bin/sh
# Shows and changes the database driver versions compiled into ctxvault.
#
#   sh scripts/drivers.sh list                      kinds, driver modules, versions in go.mod
#   sh scripts/drivers.sh versions KIND             versions of the KIND driver you can choose
#   sh scripts/drivers.sh set KIND VERSION [...]    pin one or more drivers (KIND VERSION pairs)
#   sh scripts/drivers.sh set-many "k=v k=v"        the same, in one argument (used by the Dockerfile)
#
# After "set", rebuild (sh scripts/build.sh) and check with `ctxvault drivers`.
# A server can insist on a version with backends[].driver_version.
# Leaving a driver out entirely: build with -tags no_<kind> (see docs/drivers.md).
set -eu
cd "$(dirname "$0")/.."

module() {
	case "$1" in
	postgres | postgresql | cockroachdb | yugabytedb | timescaledb) echo github.com/jackc/pgx/v5 ;;
	mysql | mariadb | tidb) echo github.com/go-sql-driver/mysql ;;
	oracle) echo github.com/sijms/go-ora/v2 ;;
	sqlserver | mssql | azuresql) echo github.com/microsoft/go-mssqldb ;;
	sqlite | sqlite3) echo modernc.org/sqlite ;;
	redis | valkey | keydb | dragonfly) echo github.com/redis/go-redis/v9 ;;
	mongodb | mongo | documentdb | ferretdb) echo go.mongodb.org/mongo-driver/v2 ;;
	cassandra | scylladb | scylla) echo github.com/gocql/gocql ;;
	dynamodb | elasticsearch | opensearch)
		echo "$1 uses the built-in HTTP client; there is no driver version to change" >&2
		return 1
		;;
	*)
		echo "unknown kind $1" >&2
		return 1
		;;
	esac
}

set_one() {
	mod=$(module "$1")
	ver=$2
	case "$ver" in v*) ;; *) ver="v$ver" ;; esac
	echo "setting $1 driver ($mod) to $ver"
	go get "$mod@$ver"
}

case "${1:-list}" in
list)
	printf '%-14s %-34s %s\n' KIND MODULE VERSION
	for k in postgres mysql oracle sqlserver sqlite redis mongodb cassandra; do
		mod=$(module "$k")
		printf '%-14s %-34s %s\n' "$k" "$mod" "$(go list -m -f '{{.Version}}' "$mod")"
	done
	printf '%-14s %-34s %s\n' dynamodb built-in - elasticsearch built-in -
	;;
versions)
	[ $# -eq 2 ] || { echo "usage: $0 versions KIND" >&2; exit 2; }
	go list -m -versions "$(module "$2")" | tr ' ' '\n' | tail -n +2 | tail -20
	;;
set)
	shift
	[ $# -ge 2 ] && [ $(($# % 2)) -eq 0 ] || { echo "usage: $0 set KIND VERSION [KIND VERSION ...]" >&2; exit 2; }
	while [ $# -gt 0 ]; do
		set_one "$1" "$2"
		shift 2
	done
	go mod tidy
	go build ./... && echo "ok: rebuild with scripts/build.sh"
	;;
set-many)
	[ $# -eq 2 ] || { echo "usage: $0 set-many \"kind=version kind=version\"" >&2; exit 2; }
	for pair in $2; do
		set_one "${pair%%=*}" "${pair#*=}"
	done
	go mod tidy
	go build ./...
	;;
*)
	echo "usage: $0 list | versions KIND | set KIND VERSION ... | set-many \"k=v ...\"" >&2
	exit 2
	;;
esac
