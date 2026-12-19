// Package chunkstore keeps chunk bytes on the local disk, one file per
// address:
//
//	<dir>/chunks/<a[4:6]>/<a[6:8]>/<address>
//
// A file starts with an 8-byte header ("CVC" + format version + flags +
// three reserved bytes) followed by the chunk, deflate-compressed when that
// saved space. Files are written to <dir>/tmp, synced and renamed into place,
// so a reader never sees a partial chunk; an existing address is never
// written twice. Every read is checked against the address.
package chunkstore

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/version"
)

// Compression modes.
const (
	CompressAuto    = "auto"
	CompressNone    = "none"
	CompressDeflate = "deflate"
)

const (
	headerLen = 8
	flagFlate = 1
)

var (
	// ErrFull means storing the chunk would exceed the configured capacity.
	ErrFull = errors.New("the local chunk store is full")
	// ErrCorrupt means a stored file does not match its address.
	ErrCorrupt = errors.New("a stored chunk does not match its address")
	// ErrNotFound means no chunk with that address is stored here.
	ErrNotFound = errors.New("chunk not stored on this node")
)

// Options configure a store.
type Options struct {
	MaxBytes    int64  // 0 = unlimited; counts bytes on disk
	Compression string // auto (default), none, deflate
	Sync        bool   // fsync files and directories (default true in config)
	// AddressKey, when set, makes new chunks get keyed addresses
	// (HMAC-SHA256); chunks with plain addresses stay readable.
	AddressKey []byte
	// PreviousKeys are earlier address keys whose chunks stay readable.
	PreviousKeys [][]byte
}

// Store is a local content-addressed chunk store. It is safe for concurrent use.
type Store struct {
	dir   string
	opt   Options
	used  atomic.Int64
	count atomic.Int64
	seq   atomic.Uint64
	mu    sync.Mutex // serializes capacity reservation
	addr  *address.Addresser
}

// Stats summarizes a store.
type Stats struct {
	Chunks   int64 `json:"chunks"`
	Bytes    int64 `json:"bytes"`
	MaxBytes int64 `json:"max_bytes"`
}

// Open opens or creates a store in dir and counts what it holds.
func Open(dir string, opt Options) (*Store, error) {
	if opt.Compression == "" {
		opt.Compression = CompressAuto
	}
	switch opt.Compression {
	case CompressAuto, CompressNone, CompressDeflate:
	default:
		return nil, fmt.Errorf("unknown compression %q (use auto, none or deflate)", opt.Compression)
	}
	for _, d := range []string{dir, filepath.Join(dir, "chunks"), filepath.Join(dir, "tmp")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, fmt.Errorf("chunk store: %w", err)
		}
	}
	s := &Store{dir: dir, opt: opt, addr: address.New(opt.AddressKey, opt.PreviousKeys...)}
	// Leftovers of interrupted writes.
	if ents, err := os.ReadDir(filepath.Join(dir, "tmp")); err == nil {
		for _, e := range ents {
			os.Remove(filepath.Join(dir, "tmp", e.Name()))
		}
	}
	err := s.Walk(func(addr string, size int64, _ time.Time) error {
		s.used.Add(size)
		s.count.Add(1)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Addresser returns how this store makes and checks addresses.
func (s *Store) Addresser() *address.Addresser { return s.addr }

// Dir returns the store directory.
func (s *Store) Dir() string { return s.dir }

// Stats returns the current usage.
func (s *Store) Stats() Stats {
	return Stats{Chunks: s.count.Load(), Bytes: s.used.Load(), MaxBytes: s.opt.MaxBytes}
}

func (s *Store) path(addr string) string {
	return filepath.Join(s.dir, "chunks", addr[4:6], addr[6:8], addr)
}

// Has reports whether addr is stored here.
func (s *Store) Has(addr string) bool {
	if !address.Valid(addr) {
		return false
	}
	_, err := os.Stat(s.path(addr))
	return err == nil
}

// Put stores data and returns its address. created is false when the chunk
// was already stored.
func (s *Store) Put(data []byte) (addr string, created bool, err error) {
	addr = s.addr.Of(data)
	created, err = s.put(addr, data)
	return addr, created, err
}

// PutAddr stores data under addr after checking that addr is its address.
func (s *Store) PutAddr(addr string, data []byte) (created bool, err error) {
	if !s.addr.Verify(addr, data) {
		return false, ErrCorrupt
	}
	created, err = s.put(addr, data)
	return created, err
}

func (s *Store) put(addr string, data []byte) (bool, error) {
	final := s.path(addr)
	if _, err := os.Stat(final); err == nil {
		return false, nil
	}
	body, flags := data, byte(0)
	if s.opt.Compression != CompressNone && len(data) >= 256 {
		var buf bytes.Buffer
		w, _ := flate.NewWriter(&buf, flate.DefaultCompression)
		w.Write(data)
		w.Close()
		// "auto" keeps the compressed form only when it saves at least 1/8.
		if s.opt.Compression == CompressDeflate || buf.Len() <= len(data)-len(data)/8 {
			body, flags = buf.Bytes(), flagFlate
		}
	}
	size := int64(headerLen + len(body))
	if err := s.reserve(size); err != nil {
		return false, err
	}
	reserved := true
	defer func() {
		if reserved {
			s.used.Add(-size)
		}
	}()
	if err := os.MkdirAll(filepath.Dir(final), 0o750); err != nil {
		return false, err
	}
	tmp := filepath.Join(s.dir, "tmp", addr+"."+strconv.FormatUint(s.seq.Add(1), 36))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return false, err
	}
	hdr := [headerLen]byte{'C', 'V', 'C', byte(version.ChunkFormat), flags}
	_, err = f.Write(hdr[:])
	if err == nil {
		_, err = f.Write(body)
	}
	if err == nil && s.opt.Sync {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		// Another writer stored the same chunk first (Windows refuses to
		// rename over an existing file).
		if _, serr := os.Stat(final); serr == nil {
			return false, nil
		}
		return false, err
	}
	if s.opt.Sync {
		syncDir(filepath.Dir(final))
	}
	reserved = false
	s.count.Add(1)
	return true, nil
}

func (s *Store) reserve(n int64) error {
	if s.opt.MaxBytes <= 0 {
		s.used.Add(n)
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used.Load()+n > s.opt.MaxBytes {
		return ErrFull
	}
	s.used.Add(n)
	return nil
}

func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

// Get returns the bytes stored under addr, checked against the address.
func (s *Store) Get(addr string) ([]byte, error) {
	if !address.Valid(addr) {
		return nil, ErrNotFound
	}
	raw, err := os.ReadFile(s.path(addr))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	data, err := decode(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrCorrupt, addr, err)
	}
	if !s.addr.Verify(addr, data) {
		return nil, fmt.Errorf("%w: %s", ErrCorrupt, addr)
	}
	return data, nil
}

func decode(raw []byte) ([]byte, error) {
	if len(raw) < headerLen || raw[0] != 'C' || raw[1] != 'V' || raw[2] != 'C' {
		return nil, errors.New("not a chunk file")
	}
	if int(raw[3]) > version.ChunkFormat {
		return nil, fmt.Errorf("chunk format %d is newer than this build supports (%d)", raw[3], version.ChunkFormat)
	}
	body := raw[headerLen:]
	if raw[4]&flagFlate == 0 {
		return body, nil
	}
	r := flate.NewReader(bytes.NewReader(body))
	defer r.Close()
	// A chunk is never larger than 16 MiB; refuse anything that inflates beyond.
	out, err := io.ReadAll(io.LimitReader(r, 16<<20+1))
	if err != nil {
		return nil, err
	}
	if len(out) > 16<<20 {
		return nil, errors.New("inflates beyond the largest chunk size")
	}
	return out, nil
}

// Delete removes addr. Removing an address that is not stored is not an error.
func (s *Store) Delete(addr string) error {
	if !address.Valid(addr) {
		return nil
	}
	p := s.path(addr)
	st, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	s.used.Add(-st.Size())
	s.count.Add(-1)
	return nil
}

// Walk calls fn for every stored chunk with its size on disk and its
// modification time. Files that are not chunks are skipped.
func (s *Store) Walk(fn func(addr string, size int64, mod time.Time) error) error {
	root := filepath.Join(s.dir, "chunks")
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() || !address.Valid(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		return fn(d.Name(), info.Size(), info.ModTime())
	})
}
