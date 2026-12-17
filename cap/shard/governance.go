package shard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
)

// Member governance (2026-12-16-architecture.md §4 故障恢复): stakers of a
// parent shard vote to replace the block producers of a child that has only
// produced fault empty blocks for a long time. The passing vote emits one
// KindMembers envelope to the child. The child executes it in whatever block
// references that parent block, empty blocks included, and switches its
// member set at the announced slot. The old members never approve it.

// KindMembers carries a MemberChange from a parent to one of its children.
const KindMembers Kind = 3

// MaxMembers bounds a governed member set.
const MaxMembers = 16

// MemberChange is the KindMembers payload: from global slot Activation on,
// Members sign the child's blocks. Epoch numbers the child's governed sets:
// the genesis set is epoch 0 and every accepted change is the previous
// epoch + 1, so a change never applies twice or out of order.
type MemberChange struct {
	Epoch      uint64
	Activation uint64
	Members    []valcap.Member
}

// CheckMembers validates an ordered member set: 1..MaxMembers members with
// unique nonempty IDs and unique nonempty keys.
func CheckMembers(ms []valcap.Member) error {
	if len(ms) == 0 || len(ms) > MaxMembers {
		return fmt.Errorf("member set needs 1..%d members", MaxMembers)
	}
	ids, keys := map[core.ID]bool{}, map[string]bool{}
	for _, m := range ms {
		k := m.Key.Algorithm + "\x00" + string(m.Key.Bytes)
		if m.ID == "" || m.Key.Algorithm == "" || len(m.Key.Bytes) == 0 || ids[m.ID] || keys[k] {
			return fmt.Errorf("member set has an empty or duplicate member")
		}
		if len(m.ID) > 255 || len(m.Key.Algorithm) > 255 || len(m.Key.Bytes) > 255 {
			return fmt.Errorf("member field too long")
		}
		ids[m.ID], keys[k] = true, true
	}
	return nil
}

// AppendMembers encodes ms as u8 count ‖ (u8 len ‖ id ‖ u8 len ‖ algorithm ‖
// u8 len ‖ key)*. Callers validate with CheckMembers first.
func AppendMembers(out []byte, ms []valcap.Member) []byte {
	out = append(out, byte(len(ms)))
	for _, m := range ms {
		out = append(append(out, byte(len(m.ID))), m.ID...)
		out = append(append(out, byte(len(m.Key.Algorithm))), m.Key.Algorithm...)
		out = append(append(out, byte(len(m.Key.Bytes))), m.Key.Bytes...)
	}
	return out
}

// ReadMembers decodes AppendMembers and returns the rest of data.
func ReadMembers(data []byte) ([]valcap.Member, []byte, error) {
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("member set truncated")
	}
	n := int(data[0])
	data = data[1:]
	field := func() ([]byte, error) {
		if len(data) == 0 || len(data) < 1+int(data[0]) {
			return nil, fmt.Errorf("member set truncated")
		}
		v := bytes.Clone(data[1 : 1+int(data[0])])
		data = data[1+int(data[0]):]
		return v, nil
	}
	out := make([]valcap.Member, 0, n)
	for range n {
		id, e := field()
		if e != nil {
			return nil, nil, e
		}
		alg, e := field()
		if e != nil {
			return nil, nil, e
		}
		key, e := field()
		if e != nil {
			return nil, nil, e
		}
		out = append(out, valcap.Member{ID: core.ID(id), Key: signcap.PublicKey{Algorithm: string(alg), Bytes: key}})
	}
	if e := CheckMembers(out); e != nil {
		return nil, nil, e
	}
	return out, data, nil
}

// SetID is the identity of an ordered member set. It equals the identity of
// a static PoA provider configured with the same members, so a genesis set
// keeps its ID once governance takes over.
func SetID(ms []valcap.Member) core.ID {
	field := func(b, v []byte) []byte {
		b = binary.BigEndian.AppendUint64(b, uint64(len(v)))
		return append(b, v...)
	}
	b := []byte("GoChainKit/validators/static/v1\x00")
	b = binary.BigEndian.AppendUint64(b, uint64(len(ms)))
	for _, m := range ms {
		b = field(b, []byte(m.ID))
		b = field(b, []byte(m.Key.Algorithm))
		b = field(b, m.Key.Bytes)
	}
	h := sha256.Sum256(b)
	return core.ID(string(h[:]))
}

// Encode is u64 epoch ‖ u64 activation ‖ members.
func (c MemberChange) Encode() []byte {
	out := binary.BigEndian.AppendUint64(nil, c.Epoch)
	out = binary.BigEndian.AppendUint64(out, c.Activation)
	return AppendMembers(out, c.Members)
}

// DecodeMemberChange inverts Encode.
func DecodeMemberChange(data []byte) (MemberChange, error) {
	if len(data) < 16 {
		return MemberChange{}, fmt.Errorf("member change truncated")
	}
	c := MemberChange{Epoch: binary.BigEndian.Uint64(data), Activation: binary.BigEndian.Uint64(data[8:])}
	ms, rest, e := ReadMembers(data[16:])
	if e != nil {
		return MemberChange{}, e
	}
	if len(rest) != 0 {
		return MemberChange{}, fmt.Errorf("member change has trailing bytes")
	}
	if c.Epoch == 0 {
		return MemberChange{}, fmt.Errorf("member change epoch must be positive")
	}
	c.Members = ms
	return c, nil
}

// Governed member state of a child shard, written by its execution model and
// read by its consensus rules from the state after a block's parent.
const (
	// MembersKey holds the active governed set: u64 epoch ‖ members.
	// Absent while the genesis set (epoch 0) is active.
	MembersKey = "shard/gov/members"
	// PendingKey holds an accepted change not yet active: u64 epoch ‖
	// u64 activation height ‖ members.
	PendingKey = "shard/gov/pending"
)

// Governed is a shard's governed member state at one block.
type Governed struct {
	// Epoch and Members are the active set; nil Members means the genesis set.
	Epoch   uint64
	Members []valcap.Member
	// Pending is an accepted change taking over at local height
	// PendingHeight; nil when none.
	Pending       []valcap.Member
	PendingEpoch  uint64
	PendingHeight uint64
}

// LastEpoch is the epoch of the latest accepted change.
func (g Governed) LastEpoch() uint64 {
	if g.Pending != nil {
		return g.PendingEpoch
	}
	return g.Epoch
}

// At returns the set signing local height h and its epoch; nil members mean
// the genesis set.
func (g Governed) At(h uint64) (uint64, []valcap.Member) {
	if g.Pending != nil && h >= g.PendingHeight {
		return g.PendingEpoch, g.Pending
	}
	return g.Epoch, g.Members
}

// StateGetter reads one key; ok is false when absent.
type StateGetter func(ctx context.Context, key string) (value []byte, ok bool, err error)

// ReadGoverned reads the governed member state.
func ReadGoverned(ctx context.Context, get StateGetter) (Governed, error) {
	var g Governed
	if v, ok, e := get(ctx, MembersKey); e != nil {
		return g, e
	} else if ok {
		if len(v) < 8 {
			return g, fmt.Errorf("corrupt governed members")
		}
		ms, rest, e := ReadMembers(v[8:])
		if e != nil || len(rest) != 0 {
			return g, fmt.Errorf("corrupt governed members")
		}
		g.Epoch, g.Members = binary.BigEndian.Uint64(v), ms
	}
	if v, ok, e := get(ctx, PendingKey); e != nil {
		return g, e
	} else if ok && !bytes.Equal(v, NoPending) {
		if len(v) < 16 {
			return g, fmt.Errorf("corrupt pending members")
		}
		ms, rest, e := ReadMembers(v[16:])
		if e != nil || len(rest) != 0 {
			return g, fmt.Errorf("corrupt pending members")
		}
		g.PendingEpoch, g.PendingHeight, g.Pending = binary.BigEndian.Uint64(v), binary.BigEndian.Uint64(v[8:]), ms
	}
	return g, nil
}

// EncodeActive is the MembersKey value.
func EncodeActive(epoch uint64, ms []valcap.Member) []byte {
	return AppendMembers(binary.BigEndian.AppendUint64(nil, epoch), ms)
}

// NoPending is the PendingKey value once a change became active.
var NoPending = []byte{0}

// EncodePending is the PendingKey value.
func EncodePending(epoch, height uint64, ms []valcap.Member) []byte {
	out := binary.BigEndian.AppendUint64(nil, epoch)
	return AppendMembers(binary.BigEndian.AppendUint64(out, height), ms)
}

// HeaderSource is implemented by reference sources that can return the
// verified header of a neighbor block, which carries its fault streak.
type HeaderSource interface {
	Header(ctx context.Context, shard uint64, id core.ID) (NeighborHeader, error)
}
