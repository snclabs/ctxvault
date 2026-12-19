// Package chunkmap encodes the ordered chunk list of a context as one value,
// so that a mapping database holds a context as a single record: the head
// fields and this one map.
//
// Binary form (for binary attributes):
//
//	"CVM" | format | chunk count (uvarint) | per chunk: digest (32 bytes), size (uvarint)
//
// Format 1 holds plain (cv1_) addresses, format 2 keyed (cvk_) ones; all
// addresses of one map are of one kind. Formats 3 and 4 are 1 and 2 followed
// by the sentence marks of the context: mark count (uvarint), then 8 bytes
// per mark.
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
	withMarks   = 2 // added to the format when marks follow
	textPrefix  = "cvm1:"
)

var b64 = base64.RawURLEncoding

// Binary encodes refs, and marks when there are any, in the binary form.
func Binary(refs []model.ChunkRef, marks model.Marks) ([]byte, error) {
	out := make([]byte, 0, 16+len(refs)*36+len(marks)*8)
	out = append(out, magic...)
	keyed := len(refs) > 0 && address.Keyed(refs[0].Address)
	f := byte(formatPlain)
	if keyed {
		f = formatKeyed
	}
	if len(marks) > 0 {
		f += withMarks
	}
	out = append(out, f)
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
	if len(marks) > 0 {
		out = binary.AppendUvarint(out, uint64(len(marks)))
		for _, m := range marks {
			out = binary.BigEndian.AppendUint64(out, m)
		}
	}
	return out, nil
}

// Text encodes refs and marks in the text form.
func Text(refs []model.ChunkRef, marks model.Marks) (string, error) {
	b, err := Binary(refs, marks)
	if err != nil {
		return "", err
	}
	return textPrefix + b64.EncodeToString(b), nil
}

// FromBinary decodes the chunk list of the binary form. total, when not
// negative, must equal the sum of the sizes.
func FromBinary(b []byte, total int64) ([]model.ChunkRef, error) {
	refs, _, err := DecodeBinary(b, total)
	return refs, err
}

// DecodeBinary decodes the chunk list and the marks of the binary form.
func DecodeBinary(b []byte, total int64) ([]model.ChunkRef, model.Marks, error) {
	refs, rest, hasMarks, err := decodeRefs(b, total)
	if err != nil {
		return nil, nil, err
	}
	if !hasMarks {
		if len(rest) != 0 {
			return nil, nil, errors.New("chunk map: trailing bytes")
		}
		return refs, nil, nil
	}
	n, k := binary.Uvarint(rest)
	if k <= 0 || uint64(len(rest)-k) != n*8 {
		return nil, nil, errors.New("chunk map: bad marks section")
	}
	rest = rest[k:]
	marks := make(model.Marks, n)
	for i := range marks {
		marks[i] = binary.BigEndian.Uint64(rest[8*i:])
	}
	return refs, marks, nil
}

func decodeRefs(b []byte, total int64) (refs []model.ChunkRef, rest []byte, hasMarks bool, err error) {
	if len(b) < 4 || string(b[:3]) != magic {
		return nil, nil, false, errors.New("not a chunk map")
	}
	f := b[3]
	if f == formatPlain+withMarks || f == formatKeyed+withMarks {
		hasMarks = true
		f -= withMarks
	}
	prefix := address.Prefix
	switch f {
	case formatPlain:
	case formatKeyed:
		prefix = address.KeyedPrefix
	default:
		return nil, nil, false, fmt.Errorf("chunk map format %d is newer than this build reads (%d)", b[3], formatKeyed+withMarks)
	}
	p := b[4:]
	n, k := binary.Uvarint(p)
	if k <= 0 || n > uint64(len(p)/33+1) {
		return nil, nil, false, errors.New("chunk map: bad count")
	}
	p = p[k:]
	refs = make([]model.ChunkRef, 0, n)
	var off int64
	for i := uint64(0); i < n; i++ {
		if len(p) < 33 {
			return nil, nil, false, errors.New("chunk map: truncated")
		}
		addr := address.FromDigest(prefix, p[:32])
		size, k := binary.Uvarint(p[32:])
		if k <= 0 || size == 0 || size > 1<<40 {
			return nil, nil, false, errors.New("chunk map: bad size")
		}
		p = p[32+k:]
		refs = append(refs, model.ChunkRef{Address: addr, Offset: off, Size: int64(size)})
		off += int64(size)
	}
	if total >= 0 && off != total {
		return nil, nil, false, fmt.Errorf("chunk map covers %d bytes, the context has %d", off, total)
	}
	return refs, p, hasMarks, nil
}

// FromText decodes the chunk list of the text form.
func FromText(s string, total int64) ([]model.ChunkRef, error) {
	refs, _, err := DecodeText(s, total)
	return refs, err
}

// DecodeText decodes the chunk list and the marks of the text form.
func DecodeText(s string, total int64) ([]model.ChunkRef, model.Marks, error) {
	rest, ok := strings.CutPrefix(s, textPrefix)
	if !ok {
		if s == "" {
			return nil, nil, errors.New("empty chunk map")
		}
		return nil, nil, errors.New("not a chunk map (unknown prefix)")
	}
	b, err := b64.DecodeString(rest)
	if err != nil {
		return nil, nil, fmt.Errorf("chunk map: %v", err)
	}
	return DecodeBinary(b, total)
}
