// Package statetree is an immutable, content-addressed 16-ary radix (Patricia)
// trie over raw state keys. Updates copy only the changed paths, so versions
// share unchanged subtrees; a version is identified by its root NodeID.
//
// The shape depends only on the key set, never on update history, so equal
// states have equal roots on every node. Node encoding and hashing are
// specified here precisely enough to serve as a consensus commitment later:
// changing them requires a new domain version.
//
// Encoding (all integers unsigned varints unless noted; paths are nibbles):
//
//	path   := uvarint(nibbleCount) packed   high nibble first, odd tail padded with 0
//	leaf   := 0x01 path uvarint(len(value)) value
//	branch := 0x02 uint16be(childBitmap) childID* flag [uvarint(len(value)) value]
//	ext    := 0x03 path childID            nibbleCount >= 1, child is a branch
//	NodeID := sha256("gochainkit/statetree/v1\x00" || encoding)
//
// Canonical form: a branch holds at least two entries (children plus value);
// a single-child valueless branch is merged into its parent path; extensions
// never point at leaves or extensions. Decoding rejects non-canonical bytes.
package statetree

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
)

// NodeID addresses one encoded node. The zero ID denotes the empty tree.
type NodeID [32]byte

// EmptyRoot is the root of the tree with no keys.
var EmptyRoot NodeID

var (
	// ErrCorrupt reports bytes that fail hashing, decoding or structural rules.
	ErrCorrupt = errors.New("statetree: corrupt node")
	// ErrMissing reports a referenced node absent from the store.
	ErrMissing = errors.New("statetree: missing node")
)

const domain = "gochainkit/statetree/v1\x00"

const (
	tagLeaf   = 0x01
	tagBranch = 0x02
	tagExt    = 0x03
)

func hashNode(enc []byte) NodeID {
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write(enc)
	var id NodeID
	h.Sum(id[:0])
	return id
}

type node interface{ isNode() }

type leaf struct {
	path  []byte // nibbles
	value []byte
}
type branch struct {
	children [16]ref
	value    []byte
	hasValue bool
}
type ext struct {
	path  []byte // nibbles, len >= 1
	child ref
}

func (*leaf) isNode()   {}
func (*branch) isNode() {}
func (*ext) isNode()    {}

// ref points at a stored node (id) or a new, not yet hashed node (mem).
type ref struct {
	id  NodeID
	mem node
}

func (r ref) empty() bool { return r.mem == nil && r.id == EmptyRoot }
func same(a, b ref) bool  { return a.id == b.id && a.mem == b.mem }

func (b *branch) entries() int {
	n := 0
	for _, c := range b.children {
		if !c.empty() {
			n++
		}
	}
	if b.hasValue {
		n++
	}
	return n
}

func appendPath(dst, nibbles []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(nibbles)))
	for i := 0; i < len(nibbles); i += 2 {
		b := nibbles[i] << 4
		if i+1 < len(nibbles) {
			b |= nibbles[i+1]
		}
		dst = append(dst, b)
	}
	return dst
}
func appendBytes(dst, v []byte) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(v))), v...)
}

// encode requires child IDs to be final (children committed).
func encode(n node, childID func(ref) NodeID) []byte {
	switch n := n.(type) {
	case *leaf:
		return appendBytes(appendPath([]byte{tagLeaf}, n.path), n.value)
	case *ext:
		id := childID(n.child)
		return append(appendPath([]byte{tagExt}, n.path), id[:]...)
	case *branch:
		var bitmap uint16
		for i, c := range n.children {
			if !c.empty() {
				bitmap |= 1 << i
			}
		}
		out := binary.BigEndian.AppendUint16([]byte{tagBranch}, bitmap)
		for _, c := range n.children {
			if !c.empty() {
				id := childID(c)
				out = append(out, id[:]...)
			}
		}
		if n.hasValue {
			return appendBytes(append(out, 1), n.value)
		}
		return append(out, 0)
	}
	panic("statetree: unknown node")
}

type decoder struct{ b []byte }

func (d *decoder) uvarint() (uint64, error) {
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		return 0, ErrCorrupt
	}
	// Reject non-minimal varints so each node has exactly one encoding.
	if len(binary.AppendUvarint(nil, v)) != n {
		return 0, ErrCorrupt
	}
	d.b = d.b[n:]
	return v, nil
}
func (d *decoder) take(n uint64) ([]byte, error) {
	if n > uint64(len(d.b)) {
		return nil, ErrCorrupt
	}
	out := d.b[:n:n]
	d.b = d.b[n:]
	return out, nil
}
func (d *decoder) path() ([]byte, error) {
	count, err := d.uvarint()
	if err != nil {
		return nil, err
	}
	if count > uint64(2*len(d.b)) {
		return nil, ErrCorrupt
	}
	packed, err := d.take((count + 1) / 2)
	if err != nil {
		return nil, err
	}
	out := make([]byte, count)
	for i := range out {
		if i%2 == 0 {
			out[i] = packed[i/2] >> 4
		} else {
			out[i] = packed[i/2] & 0x0f
		}
	}
	if count%2 == 1 && packed[len(packed)-1]&0x0f != 0 {
		return nil, ErrCorrupt
	}
	return out, nil
}
func (d *decoder) id() (ref, error) {
	b, err := d.take(32)
	if err != nil {
		return ref{}, err
	}
	var id NodeID
	copy(id[:], b)
	if id == EmptyRoot {
		return ref{}, ErrCorrupt
	}
	return ref{id: id}, nil
}

func decode(enc []byte) (node, error) {
	if len(enc) == 0 {
		return nil, ErrCorrupt
	}
	d := decoder{enc[1:]}
	var out node
	switch enc[0] {
	case tagLeaf:
		p, err := d.path()
		if err != nil {
			return nil, err
		}
		n, err := d.uvarint()
		if err != nil {
			return nil, err
		}
		v, err := d.take(n)
		if err != nil {
			return nil, err
		}
		out = &leaf{path: p, value: bytes.Clone(v)}
	case tagExt:
		p, err := d.path()
		if err != nil {
			return nil, err
		}
		if len(p) == 0 {
			return nil, ErrCorrupt
		}
		c, err := d.id()
		if err != nil {
			return nil, err
		}
		out = &ext{path: p, child: c}
	case tagBranch:
		raw, err := d.take(2)
		if err != nil {
			return nil, err
		}
		bitmap := binary.BigEndian.Uint16(raw)
		b := &branch{}
		for i := 0; i < 16; i++ {
			if bitmap&(1<<i) != 0 {
				if b.children[i], err = d.id(); err != nil {
					return nil, err
				}
			}
		}
		flag, err := d.take(1)
		if err != nil {
			return nil, err
		}
		switch flag[0] {
		case 0:
		case 1:
			n, err := d.uvarint()
			if err != nil {
				return nil, err
			}
			v, err := d.take(n)
			if err != nil {
				return nil, err
			}
			b.value, b.hasValue = bytes.Clone(v), true
		default:
			return nil, ErrCorrupt
		}
		if b.entries() < 2 {
			return nil, ErrCorrupt
		}
		out = b
	default:
		return nil, ErrCorrupt
	}
	if len(d.b) != 0 {
		return nil, ErrCorrupt
	}
	return out, nil
}

func toNibbles(key []byte) []byte {
	out := make([]byte, 2*len(key))
	for i, b := range key {
		out[2*i], out[2*i+1] = b>>4, b&0x0f
	}
	return out
}
func fromNibbles(n []byte) ([]byte, error) {
	if len(n)%2 != 0 {
		return nil, fmt.Errorf("%w: odd key path", ErrCorrupt)
	}
	out := make([]byte, len(n)/2)
	for i := range out {
		out[i] = n[2*i]<<4 | n[2*i+1]
	}
	return out, nil
}
func commonPrefix(a, b []byte) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	return i
}
func concat(a, b []byte) []byte { return append(append(make([]byte, 0, len(a)+len(b)), a...), b...) }

// MarshalText encodes the ID as lowercase hex, for JSON records.
func (id NodeID) MarshalText() ([]byte, error) { return []byte(hex.EncodeToString(id[:])), nil }
func (id *NodeID) UnmarshalText(b []byte) error {
	if len(b) != 64 {
		return fmt.Errorf("statetree: node ID must be 64 hex characters")
	}
	_, err := hex.Decode(id[:], b)
	return err
}
