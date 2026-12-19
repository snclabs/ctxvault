package app

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/snclabs/ctxvault/internal/bundle"
	"github.com/snclabs/ctxvault/internal/model"
)

// Contexts move to another machine with another mapping database through a
// bundle; a tampered bundle is refused; copying the data directory moves a
// node as it is.
func TestMoveToAnotherMachine(t *testing.T) {
	root := t.TempDir()
	dirA := filepath.Join(root, "machine-a")
	mapA := filepath.Join(root, "a-mapping.db")
	a := start(t, newConfig(t, dirA, mapA))

	docs := map[string][]byte{"team/plan": doc(30_000), "team/plan-copy": doc(30_000), "notes/n1": []byte(strings.Repeat("메모 한 줄. ", 900))}
	manifests := map[string]model.Manifest{}
	for key, body := range docs {
		ns, id, _ := strings.Cut(key, "/")
		resp, data := a.req("PUT", "/v1/contexts/"+ns+"/"+id, writeTok, body, "Content-Type", "text/plain")
		if resp.StatusCode != 201 {
			t.Fatalf("put %s: %d %s", key, resp.StatusCode, data)
		}
		var p putReply
		json.Unmarshal(data, &p)
		manifests[key] = p.Manifest
	}
	if resp, _ := a.req("GET", "/v1/admin/export", writeTok, nil); resp.StatusCode != 403 {
		t.Fatalf("export with a write token: %d", resp.StatusCode)
	}
	resp, bundleBytes := a.req("GET", "/v1/admin/export", adminTok, nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Disposition"), ".cvb") {
		t.Fatalf("export: %d", resp.StatusCode)
	}
	nodeA := a.srv.Vault.Node().ID
	a.stop() // machine A is gone

	// Machine B: empty chunk store, its own mapping database (PostgreSQL
	// when one is available, SQLite otherwise).
	cb := newConfig(t, filepath.Join(root, "machine-b"), filepath.Join(root, "b-mapping.db"))
	if dsn := os.Getenv("CTXVAULT_TEST_POSTGRES_DSN"); dsn != "" {
		cb.Mapping.Backends[0].Kind, cb.Mapping.Backends[0].DSN, cb.Mapping.Backends[0].Prefix = "postgres", dsn, randPrefix()
		if fs := cb.Check(KindOK); len(fs) > 0 {
			t.Fatal(fs)
		}
	}
	b := start(t, cb)
	defer b.stop()
	if resp, data := b.req("POST", "/v1/admin/import", adminTok, tamper(t, bundleBytes)); resp.StatusCode != 400 || !strings.Contains(string(data), "does not match") {
		t.Fatalf("tampered bundle: %d %s", resp.StatusCode, data)
	}
	resp, data := b.req("POST", "/v1/admin/import", adminTok, bundleBytes)
	if resp.StatusCode != 200 {
		t.Fatalf("import: %d %s", resp.StatusCode, data)
	}
	var rep bundle.ImportReport
	json.Unmarshal(data, &rep)
	if rep.Contexts != 3 || rep.Header.SourceNode != nodeA {
		t.Fatalf("import report: %+v", rep)
	}
	for key, body := range docs {
		ns, id, _ := strings.Cut(key, "/")
		resp, got := b.req("GET", "/v1/contexts/"+ns+"/"+id, readTok, nil)
		if resp.StatusCode != 200 || !bytes.Equal(got, body) || resp.Header.Get("Content-Type") != "text/plain" {
			t.Fatalf("%s on machine B: %d, equal=%v", key, resp.StatusCode, bytes.Equal(got, body))
		}
		_, md := b.req("GET", "/v1/contexts/"+ns+"/"+id+"/manifest", readTok, nil)
		var m model.Manifest
		json.Unmarshal(md, &m)
		if m.Root != manifests[key].Root || m.Refs[0] != manifests[key].Refs[0] || m.Node != b.srv.Vault.Node().ID || m.Version <= manifests[key].Version {
			t.Fatalf("%s: addresses or node not carried over: root %s node %s", key, m.Root, m.Node)
		}
	}
	// Importing again adds no chunk.
	_, data = b.req("POST", "/v1/admin/import", adminTok, bundleBytes)
	json.Unmarshal(data, &rep)
	if rep.NewChunks != 0 || rep.Contexts != 3 {
		t.Fatalf("second import: %+v", rep)
	}

	// Offline export from machine B's files and database.
	b.stop()
	v, closeFn, err := OpenVault(context.Background(), cb, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	sum, err := bundle.Export(context.Background(), v, &buf, nil)
	closeFn()
	if err != nil || sum.Contexts != 3 || sum.Namespaces != 2 {
		t.Fatalf("offline export: %+v %v", sum, err)
	}

	// Moving a whole node: copy the data directory to the new machine and
	// point it at the same mapping database. The node id travels with it.
	dirC := filepath.Join(root, "machine-c")
	copyDir(t, dirA, dirC)
	c := start(t, newConfig(t, dirC, mapA))
	defer c.stop()
	if c.srv.Vault.Node().ID != nodeA {
		t.Fatalf("copied node has id %s, want %s", c.srv.Vault.Node().ID, nodeA)
	}
	for key, body := range docs {
		ns, id, _ := strings.Cut(key, "/")
		if resp, got := c.req("GET", "/v1/contexts/"+ns+"/"+id, readTok, nil); resp.StatusCode != 200 || !bytes.Equal(got, body) {
			t.Fatalf("%s after copying the data directory: %d", key, resp.StatusCode)
		}
	}

}

// tamper changes one byte of the first chunk in a bundle.
func tamper(t *testing.T, in []byte) []byte {
	gr, err := gzip.NewReader(bytes.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gr)
	var out bytes.Buffer
	gw := gzip.NewWriter(&out)
	tw := tar.NewWriter(gw)
	done := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		if !done && strings.HasPrefix(h.Name, "chunks/") {
			data[0] ^= 0x20
			done = true
		}
		tw.WriteHeader(h)
		tw.Write(data)
	}
	tw.Close()
	gw.Close()
	return out.Bytes()
}

func copyDir(t *testing.T, src, dst string) {
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o640)
	})
	if err != nil {
		t.Fatal(err)
	}
}
