// Package bundle moves contexts, with their chunks and address maps, from
// one CtxVault to another as a single file.
//
// A bundle is a gzip-compressed tar archive:
//
//	ctxvault-bundle.json        format version, source node, CtxVault version
//	chunks/<address>            every chunk, under its content address
//	contexts/<namespace>.jsonl  one manifest (head and chunk addresses) per line
//	summary.json                counts, written last
//
// Chunks come before the manifests that use them, so an import that stops
// part way never records a context whose chunks it does not have. Every
// chunk is checked against its address on import, and every manifest
// against its root address. The target can use a different kind of mapping
// database than the source: the bundle does not depend on either.
package bundle

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/chunker"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/vault"
	"github.com/snclabs/ctxvault/internal/version"
)

// Format is the bundle format version.
const Format = 1

// Header describes a bundle.
type Header struct {
	Format     int      `json:"format"`
	Created    string   `json:"created"`
	SourceNode string   `json:"source_node"`
	Version    string   `json:"ctxvault_version"`
	Namespaces []string `json:"namespaces"`
}

// Summary is written at the end of an export and returned by both sides.
type Summary struct {
	Namespaces int   `json:"namespaces"`
	Contexts   int   `json:"contexts"`
	Chunks     int   `json:"chunks"`
	ChunkBytes int64 `json:"chunk_bytes"`
}

// Export writes the contexts of the given namespaces (all when empty) to w.
func Export(ctx context.Context, v *vault.Vault, w io.Writer, namespaces []string) (*Summary, error) {
	if len(namespaces) == 0 {
		nss, err := v.Namespaces(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing namespaces: %w", err)
		}
		namespaces = nss
	}
	sort.Strings(namespaces)
	// Collect the manifests first: chunks are written before them.
	byNS := map[string][]*model.Manifest{}
	for _, ns := range namespaces {
		if err := model.ValidNamespace(ns); err != nil {
			return nil, err
		}
		after := ""
		for {
			heads, _, err := v.List(ctx, ns, after, 500)
			if err != nil {
				return nil, fmt.Errorf("listing %s: %w", ns, err)
			}
			for _, h := range heads {
				m, _, err := v.Manifest(ctx, ns, h.ID)
				if errors.Is(err, model.ErrNotFound) {
					continue // deleted meanwhile
				}
				if err != nil {
					return nil, fmt.Errorf("reading %s/%s: %w", ns, h.ID, err)
				}
				byNS[ns] = append(byNS[ns], m)
			}
			if len(heads) < 500 {
				break
			}
			after = heads[len(heads)-1].ID
		}
	}

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	now := time.Now().UTC()
	put := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o640, Size: int64(len(data)), ModTime: now, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	hdr, _ := json.MarshalIndent(Header{Format: Format, Created: now.Format(time.RFC3339), SourceNode: v.Node().ID, Version: version.Version, Namespaces: namespaces}, "", "  ")
	if err := put("ctxvault-bundle.json", hdr); err != nil {
		return nil, err
	}
	sum := &Summary{Namespaces: len(namespaces)}
	written := map[string]bool{}
	for _, ns := range namespaces {
		for _, m := range byNS[ns] {
			for _, r := range m.Refs {
				if written[r.Address] {
					continue
				}
				data, err := v.ChunkFor(ctx, m.Node, r.Address)
				if err != nil {
					return nil, fmt.Errorf("chunk %s of %s/%s: %w", r.Address, ns, m.ID, err)
				}
				if err := put("chunks/"+r.Address, data); err != nil {
					return nil, err
				}
				written[r.Address] = true
				sum.Chunks++
				sum.ChunkBytes += int64(len(data))
			}
		}
	}
	for _, ns := range namespaces {
		var b strings.Builder
		for _, m := range byNS[ns] {
			line, _ := json.Marshal(m)
			b.Write(line)
			b.WriteByte('\n')
			sum.Contexts++
		}
		if err := put("contexts/"+ns+".jsonl", []byte(b.String())); err != nil {
			return nil, err
		}
	}
	s, _ := json.MarshalIndent(sum, "", "  ")
	if err := put("summary.json", s); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return sum, gz.Close()
}

// ImportReport describes an import.
type ImportReport struct {
	Header     Header            `json:"bundle"`
	Chunks     int               `json:"chunks"`
	NewChunks  int               `json:"new_chunks"`
	Contexts   int               `json:"contexts"`
	Superseded int               `json:"superseded"`
	Converted  int               `json:"converted"` // contexts whose addresses were remade for this node's key
	Failed     map[string]string `json:"failed,omitempty"`
}

// Import reads a bundle from r into v: chunks into the local store (each
// checked against its address), then every manifest as a context of this
// node, written to all mapping databases under the write policy.
func Import(ctx context.Context, v *vault.Vault, r io.Reader) (*ImportReport, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("not a CtxVault bundle (gzip): %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	rep := &ImportReport{Failed: map[string]string{}}
	sawHeader := false
	created := map[string]bool{}  // chunks this import added under the bundle's addresses
	replaced := map[string]bool{} // of those, the ones stored again under this node's addresses
	defer func() {
		// A converted chunk is kept only under its new address.
		for a := range replaced {
			if created[a] {
				v.Store().Delete(a)
			}
		}
	}()
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return rep, fmt.Errorf("reading the bundle: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(h.Name)
		switch {
		case name == "ctxvault-bundle.json":
			data, err := io.ReadAll(io.LimitReader(tr, 1<<20))
			if err != nil {
				return rep, err
			}
			if err := json.Unmarshal(data, &rep.Header); err != nil {
				return rep, fmt.Errorf("bundle header: %w", err)
			}
			if rep.Header.Format > Format {
				return rep, fmt.Errorf("bundle format %d is newer than this build reads (%d)", rep.Header.Format, Format)
			}
			sawHeader = true
		case !sawHeader:
			return rep, errors.New("not a CtxVault bundle: the header must come first")
		case strings.HasPrefix(name, "chunks/"):
			addr := strings.TrimPrefix(name, "chunks/")
			if !address.Valid(addr) || h.Size > chunker.MaxChunk {
				return rep, fmt.Errorf("bundle entry %q is not a chunk", h.Name)
			}
			data, err := io.ReadAll(io.LimitReader(tr, chunker.MaxChunk+1))
			if err != nil {
				return rep, err
			}
			wasNew, err := v.Store().PutAddr(addr, data)
			if err != nil {
				if address.Keyed(addr) {
					return rep, fmt.Errorf("chunk %s: %w (the bundle has keyed addresses: this node needs the source's key as storage.address_key, or in storage.previous_address_keys to convert them)", addr, err)
				}
				return rep, fmt.Errorf("chunk %s: %w", addr, err)
			}
			rep.Chunks++
			if wasNew {
				rep.NewChunks++
				created[addr] = true
			}
		case strings.HasPrefix(name, "contexts/") && strings.HasSuffix(name, ".jsonl"):
			sc := bufio.NewScanner(tr)
			sc.Buffer(make([]byte, 1<<20), 64<<20)
			for sc.Scan() {
				if len(strings.TrimSpace(sc.Text())) == 0 {
					continue
				}
				var m model.Manifest
				if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
					return rep, fmt.Errorf("%s: %w", name, err)
				}
				results, olds, err := v.Adopt(ctx, &m)
				for _, o := range olds {
					replaced[o] = true
				}
				if len(olds) > 0 {
					rep.Converted++
				}
				key := m.Namespace + "/" + m.ID
				if err != nil {
					rep.Failed[key] = err.Error()
					continue
				}
				superseded := false
				for _, r := range results {
					if r == "superseded" {
						superseded = true
					}
				}
				if superseded {
					rep.Superseded++
				}
				rep.Contexts++
			}
			if err := sc.Err(); err != nil {
				return rep, fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	if !sawHeader {
		return rep, errors.New("not a CtxVault bundle: no header")
	}
	if len(rep.Failed) == 0 {
		rep.Failed = nil
	}
	return rep, nil
}
