// Package model defines what CtxVault writes to mapping databases: a context
// head and the ordered list of chunk addresses behind it. Chunk bytes are
// never part of it; they stay in the local chunk store of the node named in
// the head.
package model

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Limits on names. They keep every name valid as part of a table, collection,
// index or key name in every supported database.
const (
	MaxNamespace = 32
	MaxID        = 128
	MaxLabels    = 16
	MaxLabelKey  = 64
	MaxLabelVal  = 256
	MaxCType     = 128
)

var (
	nsRe    = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	idRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@~-]*$`)
	labelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// ChunkRef places one chunk inside a context.
type ChunkRef struct {
	Address string `json:"address"`
	Offset  int64  `json:"offset"`
	Size    int64  `json:"size"`
}

// Head describes a context without its chunk list.
type Head struct {
	Namespace   string            `json:"namespace"`
	ID          string            `json:"id"`
	Version     int64             `json:"version"`
	Root        string            `json:"root"`
	Bytes       int64             `json:"bytes"`
	Chunks      int               `json:"chunks"`
	ContentType string            `json:"content_type,omitempty"`
	Strategy    string            `json:"strategy"`
	Node        string            `json:"node"`
	Labels      map[string]string `json:"labels,omitempty"`
	CreatedMs   int64             `json:"created_ms"`
	UpdatedMs   int64             `json:"updated_ms"`
}

// Marks are sentence marks: 64-bit fingerprints of the sentences of a text
// context, sorted and without repeats. Two contexts that share a mark share
// a sentence, even when no whole chunk is the same. In JSON they are one
// base64url string of 8 bytes per mark.
type Marks []uint64

func (m Marks) MarshalJSON() ([]byte, error) {
	b := make([]byte, 8*len(m))
	for i, v := range m {
		binary.BigEndian.PutUint64(b[8*i:], v)
	}
	return json.Marshal(base64.RawURLEncoding.EncodeToString(b))
}

func (m *Marks) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b)%8 != 0 {
		return errors.New("marks: not a base64url string of 8-byte marks")
	}
	out := make(Marks, len(b)/8)
	for i := range out {
		out[i] = binary.BigEndian.Uint64(b[8*i:])
	}
	*m = out
	return nil
}

// Manifest is a head with its ordered chunk list and, for text, its
// sentence marks.
type Manifest struct {
	Head
	Refs  []ChunkRef `json:"refs"`
	Marks Marks      `json:"marks,omitempty"`
}

// Node is one CtxVault server and the URL its peers reach it at.
type Node struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	UpdatedMs int64  `json:"updated_ms"`
}

// Errors shared by every backend.
var (
	ErrNotFound = errors.New("not found")
	// ErrStale means the database already holds a newer version of the
	// context; the write was not applied.
	ErrStale = errors.New("a newer version is already stored")
)

// ValidNamespace checks a namespace name.
func ValidNamespace(ns string) error {
	if ns == "" || len(ns) > MaxNamespace || !nsRe.MatchString(ns) {
		return fmt.Errorf("namespace %q: use 1-%d characters, a lower-case letter first, then lower-case letters, digits or '_'", ns, MaxNamespace)
	}
	return nil
}

// ValidID checks a context id.
func ValidID(id string) error {
	if id == "" || len(id) > MaxID || !idRe.MatchString(id) {
		return fmt.Errorf("id %q: use 1-%d characters from A-Z a-z 0-9 . _ : @ ~ -, starting with a letter or digit", id, MaxID)
	}
	return nil
}

// ValidLabels checks the optional labels of a context.
func ValidLabels(l map[string]string) error {
	if len(l) > MaxLabels {
		return fmt.Errorf("at most %d labels", MaxLabels)
	}
	for k, v := range l {
		if len(k) > MaxLabelKey || !labelRe.MatchString(k) {
			return fmt.Errorf("label key %q: use up to %d characters from A-Z a-z 0-9 . _ -", k, MaxLabelKey)
		}
		if len(v) > MaxLabelVal || strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("label %q: the value must be one line of at most %d bytes", k, MaxLabelVal)
		}
	}
	return nil
}

// ValidContentType checks a media type for storing.
func ValidContentType(ct string) error {
	if len(ct) > MaxCType || strings.ContainsAny(ct, "\x00\r\n") {
		return fmt.Errorf("content type: at most %d bytes on one line", MaxCType)
	}
	return nil
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

var (
	idMu   sync.Mutex
	idLast int64
	idSeq  [10]byte
)

// NewID returns a 26-character id that sorts by creation time: 48 bits of
// milliseconds followed by 80 random bits, in Crockford base32. Ids made in
// the same millisecond by one process still sort in order of creation.
func NewID() string {
	idMu.Lock()
	ms := time.Now().UnixMilli()
	if ms <= idLast {
		ms = idLast
		for i := len(idSeq) - 1; i >= 0; i-- {
			idSeq[i]++
			if idSeq[i] != 0 {
				break
			}
		}
	} else {
		idLast = ms
		if _, err := rand.Read(idSeq[:]); err != nil {
			panic(err)
		}
		idSeq[0] &= 0x7f // room to count up within one millisecond
	}
	var b [16]byte
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	copy(b[6:], idSeq[:])
	idMu.Unlock()
	// 128 bits -> 26 base32 digits (the first carries 3 bits).
	out := make([]byte, 26)
	var acc uint64
	bits := 0
	pos := 25
	for i := 15; i >= 0; i-- {
		acc |= uint64(b[i]) << bits
		bits += 8
		for bits >= 5 && pos >= 0 {
			out[pos] = crockford[acc&31]
			acc >>= 5
			bits -= 5
			pos--
		}
	}
	if pos >= 0 {
		out[pos] = crockford[acc&31]
	}
	return string(out)
}
