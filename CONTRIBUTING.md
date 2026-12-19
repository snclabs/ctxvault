# Contributing

1. `go vet ./...`, `gofmt -l .` (must print nothing) and `go test ./...`.
2. Changes to a mapping database: run the contract tests against that
   database (`CTXVAULT_TEST_<KIND>_DSN=… go test -run 'TestBackendContract|TestConcurrentWriters' ./internal/app/`,
   or `scripts/test-databases.sh`) and say which ones you ran.
3. A change to what is written to databases or to chunk files bumps
   `version.Schema` or `version.ChunkFormat` and is described in CHANGELOG.md.
4. Keep the English and Korean READMEs in step; diagrams come from
   `docs/images/generate.py`.

CI (`.github/workflows/ci.yml`) runs only when started by hand from the
Actions tab.
