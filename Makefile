# Common tasks. Every target wraps a script in scripts/, so the same steps
# work without make.
TAGS ?=
DRIVER_VERSIONS ?=

.PHONY: build build-all test test-databases vet fmt drivers image clean

build:
	sh scripts/build.sh --tags "$(TAGS)"

build-all:
	sh scripts/build.sh --all --tags "$(TAGS)"

test:
	go test -count=1 ./...

# Starts local database servers from PG_BINDIR, MARIADB_BASEDIR and REDIS_SERVER.
test-databases:
	sh scripts/test-databases.sh

vet:
	go vet ./...
	test -z "$$(gofmt -l .)"

fmt:
	gofmt -w .

drivers:
	sh scripts/drivers.sh list

# make image DRIVER_VERSIONS="postgres=v5.12.0 redis=v9.17.0" TAGS="no_oracle"
image:
	docker build --build-arg VERSION=$$(cat VERSION) --build-arg DRIVER_VERSIONS="$(DRIVER_VERSIONS)" --build-arg BUILD_TAGS="$(TAGS)" -t ctxvault:$$(cat VERSION) .

clean:
	go clean -cache -testcache
