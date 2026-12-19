package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/chunker"
	"github.com/snclabs/ctxvault/internal/chunkstore"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/vault"
)

// listOnly hides a backend's Scan, to time the List-and-Get path.
type listOnly struct{ backend.Backend }

// Lookup over many contexts: one streaming pass versus List and Get.
// Runs with CTXVAULT_SCALE=<contexts> (scripts/test-databases.sh sets none).
func TestLookupScale(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("CTXVAULT_SCALE"))
	if n <= 0 {
		t.Skip("NOT RUN: set CTXVAULT_SCALE=20000 to measure")
	}
	for _, kind := range []string{"sqlite", "postgres", "mysql", "redis"} {
		t.Run(kind, func(t *testing.T) {
			dsn := dsnFor(t, kind)
			if dsn == "" {
				t.Skip("NOT RUN")
			}
			b := openBackend(t, backend.Config{Name: "main", Kind: kind, DSN: dsn, Prefix: randPrefix(), AutoCreate: true, Timeout: time.Minute})
			ctx := context.Background()
			// n contexts of 12 chunks; context i shares one chunk with i+1.
			var wg sync.WaitGroup
			sem := make(chan struct{}, 16)
			for i := 0; i < n; i++ {
				wg.Add(1)
				sem <- struct{}{}
				go func(i int) {
					defer wg.Done()
					defer func() { <-sem }()
					m := manifest("scale", fmt.Sprintf("c%07d", i), int64(1000+i), 12, fmt.Sprint(i))
					m.Refs[11].Address = address.Of([]byte(fmt.Sprint("link", i+1)))
					m.Refs[0].Address = address.Of([]byte(fmt.Sprint("link", i)))
					if err := b.Put(ctx, m); err != nil {
						t.Error(err)
					}
				}(i)
			}
			wg.Wait()
			store, _ := chunkstore.Open(t.TempDir(), chunkstore.Options{})
			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
			query := []string{address.Of([]byte(fmt.Sprint("link", n/2)))}
			for _, mode := range []string{"scan", "list+get", "cached"} {
				var be backend.Backend = b
				if mode == "list+get" {
					be = listOnly{b}
				}
				opt := vault.Options{Node: model.Node{ID: "n"}, Chunking: chunker.Options{Strategy: "auto"}, Logger: quiet}
				if mode == "cached" {
					opt.LookupCacheTTL = time.Hour
				}
				v := vault.New(store, []vault.Named{{Name: "main", Kind: kind, Backend: be}}, opt)
				if mode == "cached" { // fill the cache; the timed lookup is served from memory
					v.Lookup(ctx, query, []string{"scale"}, false)
				}
				start := time.Now()
				res, err := v.Lookup(ctx, query, []string{"scale"}, false)
				took := time.Since(start)
				if err != nil {
					t.Fatal(err)
				}
				ids := []string{}
				for _, m := range res.Matches {
					ids = append(ids, m.ID)
				}
				if res.Scanned != n || len(res.Matches) != 2 {
					t.Fatalf("%s: scanned %d, matches %v", mode, res.Scanned, ids)
				}
				t.Logf("RESULT %-8s %-9s %6d contexts  %8.0f ms  matches %s", kind, mode, n, float64(took.Microseconds())/1000, strings.Join(ids, ","))
			}
		})
	}
}
