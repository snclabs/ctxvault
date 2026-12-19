// Package version holds the build identity and the contract versions that
// change independently of the release number.
package version

// Set at build time with -ldflags "-X github.com/snclabs/ctxvault/internal/version.Version=...".
var (
	Version = "0.1.0"
	Commit  = "unknown"
	Date    = "unknown"
)

const (
	// API is the version of the HTTP API under /v1.
	API = 1
	// Schema is the version of the tables, keys and documents written to
	// mapping databases. A database holding a newer schema is refused.
	Schema = 1
	// ChunkFormat is the version of the local chunk file format.
	ChunkFormat = 1
	// Config is the version of the configuration file format.
	Config = 1
)

// String returns "0.1.0 (commit abc1234, built 2026-12-19)".
func String() string {
	return Version + " (commit " + Commit + ", built " + Date + ")"
}
