// Package chunkmap encodes the ordered chunk list of a context as one value,
// so that a mapping database holds a context as a single record: the head
// fields and this one map.
//
// Binary form (for binary attributes):
//
//	"CVM" | format | chunk count (uvarint) | per chunk: digest (32 bytes), size (uvarint)
//
// Format 1 holds plain (cv1_) addresses, format 2 keyed (cvk_) ones; all
// addresses of one map are of one kind.
//
// Text form (for text columns, keys and documents): "cvm1:" followed by the
// binary form in unpadded base64url. Offsets are not stored; they are the
// running sum of the sizes. A 10,000-chunk context takes about 360 KB
// binary or 480 KB as text.
package chunkmap

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/snclabs/ctxvault/internal/address"
	"github.com/snclabs/ctxvault/internal/model"
)

const (
	magic       = "CVM"
	formatPlain = 1
	formatKeyed = 2
	textPrefix  = "cvm1:"
)

var b64 = base64.RawURLEncoding

// Binary encodes refs in the binary form.
func Binary(refs []model.ChunkRef) ([]byte, error) {
	out := make([]byte, 0, 8+len(refs)*36)
	out = append(out, magic...)
	keyed := len(refs) > 0 && address.Keyed(refs[0].Address)
	if keyed {
		out = append(out, formatKeyed)
	} else {
		out = append(out, formatPlain)
	}
	out = binary.AppendUvarint(out, uint64(len(refs)))
	var off int64
	for i, r := range refs {
		d, ok := address.Digest(r.Address)
		if !ok {
			return nil, fmt.Errorf("chunk %d: %q is not an address", i, r.Address)
		}
		if address.Keyed(r.Address) != keyed {
			return nil, fmt.Errorf("chunk %d: plain and keyed addresses in one context", i)
		}
		if r.Offset != off || r.Size <= 0 {
			return nil, fmt.Errorf("chunk %d: offset %d and size %d do not follow the previous chunk", i, r.Offset, r.Size)
		}
		out = append(out, d...)
		out = binary.AppendUvarint(out, uint64(r.Size))
		off += r.Size
	}
	return out, nil
}

// Text encodes refs in the text form.
func Text(refs []model.ChunkRef) (string, error) {
	b, err := Binary(refs)
	if err != nil {
		return "", err
	}
	return textPrefix + b64.EncodeToString(b), nil
}

// FromBinary decodes the binary form. total, when not negative, must equal
// the sum of the sizes.
func FromBinary(b []byte, total int64) ([]model.ChunkRef, error) {
	if len(b) < 4 || string(b[:3]) != magic {
		return nil, errors.New("not a chunk map")
	}
	prefix := address.Prefix
	switch b[3] {
	case formatPlain:
	case formatKeyed:
		prefix = address.KeyedPrefix
	default:
		return nil, fmt.Errorf("chunk map format %d is newer than this build reads (%d)", b[3], formatKeyed)
	}
	p := b[4:]
	n, k := binary.Uvarint(p)
	if k <= 0 || n > uint64(len(p)/33+1) {
		return nil, errors.New("chunk map: bad count")
	}
	p = p[k:]
	refs := make([]model.ChunkRef, 0, n)
	var off int64
	for i := uint64(0); i < n; i++ {
		if len(p) < 33 {
			return nil, errors.New("chunk map: truncated")
		}
		addr := address.FromDigest(prefix, p[:32])
		size, k := binary.Uvarint(p[32:])
		if k <= 0 || size == 0 || size > 1<<40 {
			return nil, errors.New("chunk map: bad size")
		}
		p = p[32+k:]
		refs = append(refs, model.ChunkRef{Address: addr, Offset: off, Size: int64(size)})
		off += int64(size)
	}
	if len(p) != 0 {
		return nil, errors.New("chunk map: trailing bytes")
	}
	if total >= 0 && off != total {
		return nil, fmt.Errorf("chunk map covers %d bytes, the context has %d", off, total)
	}
	return refs, nil
}

// FromText decodes the text form.
func FromText(s string, total int64) ([]model.ChunkRef, error) {
	rest, ok := strings.CutPrefix(s, textPrefix)
	if !ok {
		if s == "" {
			return nil, errors.New("empty chunk map")
		}
		return nil, errors.New("not a chunk map (unknown prefix)")
	}
	b, err := b64.DecodeString(rest)
	if err != nil {
		return nil, fmt.Errorf("chunk map: %v", err)
	}
	return FromBinary(b, total)
}
