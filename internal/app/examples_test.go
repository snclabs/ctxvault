package app

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/config"
)

// The shipped configurations load and have no problem other than the
// secrets an operator supplies (files and environment variables).
func TestShippedConfigurations(t *testing.T) {
	files, _ := filepath.Glob("../../configs/examples/*.yaml")
	files = append(files, "../../configs/container.yaml")
	if len(files) < 10 {
		t.Fatalf("found only %d configuration files", len(files))
	}
	for _, f := range files {
		c, err := config.Load(f, nil)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, fd := range c.Check(KindOK) {
			m := fd.String()
			if strings.Contains(m, "no such file") || strings.Contains(m, "environment variable") || strings.Contains(m, "no token is configured") || strings.Contains(m, "set dsn") {
				continue
			}
			t.Errorf("%s: %s", filepath.Base(f), m)
		}
	}
}
