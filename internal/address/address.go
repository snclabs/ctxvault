// Package address derives the content address of a chunk.
//
// An address is "cv1_" followed by the SHA-256 digest of the chunk's bytes in
// lower-case base32 without padding: 56 ASCII characters that are safe in
// URLs, file names, database identifiers and key names. Equal bytes always
// get the same address, so a chunk is stored once however many contexts use
// it, and a chunk read back can be checked against its own address.
package address

import (
	"crypto/sha256"
	"encoding/base32"
	"strings"
)

// Prefix marks the address format and its version.
const Prefix = "cv1_"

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
	if len(s) != Len || !strings.HasPrefix(s, Prefix) {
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

// FromDigest returns the address of a 32-byte SHA-256 digest.
func FromDigest(d []byte) string {
	return Prefix + enc.EncodeToString(d)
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
