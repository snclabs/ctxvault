#!/bin/sh
# Builds ctxvault for this machine (dist/host) or, with --all, for Linux,
# macOS and Windows on amd64 and arm64 (dist/<os>-<arch>). Pure Go: no C
# compiler is needed for any target.
#
#   sh scripts/build.sh [--all] [--tags "no_oracle no_sqlserver"]
set -eu
cd "$(dirname "$0")/.."
ALL=0
TAGS=""
while [ $# -gt 0 ]; do
	case "$1" in
	--all) ALL=1 ;;
	--tags)
		TAGS=$2
		shift
		;;
	*)
		echo "unknown option $1" >&2
		exit 2
		;;
	esac
	shift
done
VERSION=$(cat VERSION)
COMMIT=$(git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE=$(date -u +%Y-%m-%dT%H:%M:%SZ)
PKG=github.com/snclabs/ctxvault/internal/version
LDFLAGS="-s -w -X $PKG.Version=$VERSION -X $PKG.Commit=$COMMIT -X $PKG.Date=$DATE"
build() { # goos goarch outdir
	ext=""
	[ "$1" = windows ] && ext=.exe
	mkdir -p "$3"
	CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -trimpath -tags "$TAGS" -ldflags "$LDFLAGS" -o "$3/ctxvault$ext" ./cmd/ctxvault
	echo "built $3/ctxvault$ext"
}
if [ "$ALL" = 1 ]; then
	for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
		build "${t%/*}" "${t#*/}" "dist/${t%/*}-${t#*/}"
	done
else
	build "$(go env GOOS)" "$(go env GOARCH)" dist/host
fi
