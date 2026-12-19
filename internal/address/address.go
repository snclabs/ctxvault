// Package address derives the content address of a chunk.
//
// An address is a 4-character prefix and a 32-byte digest of the chunk's
// bytes in lower-case base32 without padding: 56 ASCII characters that are
// safe in URLs, file names, database identifiers and key names.
//
//	cv1_  SHA-256 of the bytes
//	cvk_  HMAC-SHA256 of the bytes under the store's address key
//
// Equal bytes get the same address under the same key, so a chunk is stored
// once however many contexts use it, and a chunk read back can be checked
// against its own address. A keyed address cannot be reproduced without the
// key, so seeing it does not let anyone confirm a guess about the content.
package address

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"strings"
)

// Prefixes mark the address kind.
const (
	Prefix      = "cv1_"
	KeyedPrefix = "cvk_"
)

// Len is the length of an address in bytes.
const Len = len(Prefix) + 52

var enc = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Of returns the address of data.
func Of(data []byte) string {
	sum := sha256.Sum256(data)
	return Prefix + enc.EncodeToString(sum[:])
}

// Valid reports whether s is a well-formed address.
func Valid(s string) bool {
	if len(s) != Len || !strings.HasPrefix(s, Prefix) && !strings.HasPrefix(s, KeyedPrefix) {
		return false
	}
	for i := len(Prefix); i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	_, err := enc.DecodeString(s[len(Prefix):])
	return err == nil
}

// Digest returns the 32-byte digest an address encodes.
func Digest(s string) ([]byte, bool) {
	if !Valid(s) {
		return nil, false
	}
	b, err := enc.DecodeString(s[len(Prefix):])
	return b, err == nil && len(b) == sha256.Size
}

// FromDigest returns the address of a 32-byte digest with the given prefix.
func FromDigest(prefix string, d []byte) string {
	return prefix + enc.EncodeToString(d)
}

// Keyed reports whether an address was made with an address key.
func Keyed(s string) bool { return strings.HasPrefix(s, KeyedPrefix) }

// Addresser computes and checks addresses, keyed when it has a key. The zero
// value and nil make plain SHA-256 addresses.
type Addresser struct {
	key      []byte
	previous [][]byte // earlier keys: their addresses still verify
}

// New returns an Addresser; an empty key gives plain addresses. Addresses
// made with any of the previous keys still verify, which is what lets a
// store change its key (see Vault.Readdress).
func New(key []byte, previous ...[]byte) *Addresser {
	a := &Addresser{}
	if len(key) > 0 {
		a.key = append([]byte(nil), key...)
	}
	for _, p := range previous {
		if len(p) > 0 {
			a.previous = append(a.previous, append([]byte(nil), p...))
		}
	}
	return a
}

func keyed(key, data []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return KeyedPrefix + enc.EncodeToString(m.Sum(nil))
}

// Foreign reports whether addr may not be an address this Addresser would
// make now: it is of the other kind, or it is keyed and earlier keys exist.
func (a *Addresser) Foreign(addr string) bool {
	if Keyed(addr) != a.Keyed() {
		return true
	}
	return a.Keyed() && a != nil && len(a.previous) > 0
}

// Keyed reports whether this Addresser makes keyed addresses.
func (a *Addresser) Keyed() bool { return a != nil && len(a.key) > 0 }

// Of returns the address of data.
func (a *Addresser) Of(data []byte) string {
	if !a.Keyed() {
		return Of(data)
	}
	return keyed(a.key, data)
}

// Mark returns the 64-bit fingerprint of a normalized sentence: keyed when
// the Addresser has a key. The input is domain-separated from addresses.
func (a *Addresser) Mark(sentence string) uint64 {
	var sum []byte
	if a.Keyed() {
		m := hmac.New(sha256.New, a.key)
		m.Write([]byte("ctxvault-mark\x00"))
		m.Write([]byte(sentence))
		sum = m.Sum(nil)
	} else {
		h := sha256.New()
		h.Write([]byte("ctxvault-mark\x00"))
		h.Write([]byte(sentence))
		sum = h.Sum(nil)
	}
	return binary.BigEndian.Uint64(sum[:8])
}

// Verify reports whether addr is the address of data. A plain address is
// checked with SHA-256 whatever the key; a keyed one needs the same key.
func (a *Addresser) Verify(addr string, data []byte) bool {
	switch {
	case strings.HasPrefix(addr, Prefix):
		return hmac.Equal([]byte(Of(data)), []byte(addr))
	case strings.HasPrefix(addr, KeyedPrefix) && a != nil:
		if a.Keyed() && hmac.Equal([]byte(keyed(a.key, data)), []byte(addr)) {
			return true
		}
		for _, p := range a.previous {
			if hmac.Equal([]byte(keyed(p, data)), []byte(addr)) {
				return true
			}
		}
	}
	return false
}

// Root returns the address of an ordered list of chunk addresses and sizes,
// which identifies the whole context: two contexts have the same root
// exactly when they hold the same bytes split the same way.
func Root(addrs []string, sizes []int64) string {
	h := sha256.New()
	var num [20]byte
	for i, a := range addrs {
		h.Write([]byte(a))
		h.Write([]byte{':'})
		n := appendInt(num[:0], sizes[i])
		h.Write(n)
		h.Write([]byte{'\n'})
	}
	return Prefix + enc.EncodeToString(h.Sum(nil))
}

func appendInt(b []byte, v int64) []byte {
	if v == 0 {
		return append(b, '0')
	}
	var tmp [20]byte
	i := len(tmp)
	for v > 0 {
		i--
		tmp[i] = byte('0' + v%10)
		v /= 10
	}
	return append(b, tmp[i:]...)
}
