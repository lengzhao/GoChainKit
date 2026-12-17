package shard

import (
	"errors"
	"fmt"
	"math/bits"
	"slices"
)

// Multi-hop routing (cross-shard.md D12): a message travels the unique tree
// path from its origin to its signed final destination, one neighbor per K
// slots. Only the origin debits and charges fees; every other hop forwards
// the unchanged message, rewriting NextHop alone, and the destination
// credits. The destination comes from the signed transaction, never from an
// address.

// ErrQuota reports that the origin's per-slot quota for a destination is
// used up. The transaction is not invalid; it waits for a later slot.
var ErrQuota = errors.New("pair quota exhausted for this slot")

// NextHop is the neighbor of src on the unique tree path to dst (src ≠ dst):
// the child whose subtree holds dst, else the parent.
func NextHop(src, dst uint64) uint64 {
	if src == 0 || dst == 0 || src == dst {
		return 0
	}
	for x := dst; x > src; {
		p := x / 2
		if p == src {
			return x
		}
		x = p
	}
	return src / 2
}

// Path lists the shards from src to dst inclusive along the tree.
func Path(src, dst uint64) []uint64 {
	if src == 0 || dst == 0 {
		return nil
	}
	var up, down []uint64
	a, b := src, dst
	for a != b {
		if a > b {
			up = append(up, a)
			a = a / 2
		} else {
			down = append(down, b)
			b = b / 2
		}
	}
	up = append(up, a)
	slices.Reverse(down)
	return append(up, down...)
}

// Hop is one shard of a route and the global slot it processes the message.
type Hop struct {
	Shard uint64
	Slot  uint64
}

// Hops is the schedule of a message the origin emits at global slot: the
// origin itself, each forwarding shard and the destination, K slots apart.
// Wallets and status queries use it to know which block of which shard to
// look at.
func (l *Layout) Hops(origin, dst uint64, slot uint64) ([]Hop, error) {
	path := Path(origin, dst)
	if len(path) == 0 {
		return nil, errors.New("shard zero is reserved")
	}
	out := make([]Hop, len(path))
	for i, s := range path {
		hi, d := bits.Mul64(uint64(i), l.Delay)
		at, carry := bits.Add64(slot, d, 0)
		if hi != 0 || carry != 0 {
			return nil, fmt.Errorf("route %d→%d from slot %d overflows", origin, dst, slot)
		}
		out[i] = Hop{Shard: s, Slot: at}
	}
	return out, nil
}

// Route builds the first-hop envelope of a message Shard originates at
// global slot toward the signed destination dst.
func (l *Layout) Route(slot uint64, kind Kind, originTx [HashSize]byte, dst uint64, payload []byte) (Envelope, error) {
	if dst == l.Shard {
		return Envelope{}, fmt.Errorf("destination is the origin shard")
	}
	m := Envelope{Version: EnvelopeVersion, Kind: kind, Platform: l.Platform, Origin: l.Shard, OriginTx: originTx,
		Dst: dst, NextHop: NextHop(l.Shard, dst), Payload: payload}
	if e := m.Validate(); e != nil {
		return Envelope{}, e
	}
	if e := l.checkHop(m, l.Shard, m.NextHop, slot); e != nil {
		return Envelope{}, e
	}
	if !l.live(slot, m.NextHop) {
		return Envelope{}, fmt.Errorf("next hop %d of shard %d is not live at slot %d", m.NextHop, l.Shard, slot)
	}
	return m, nil
}

// live reports whether shard n is a neighbor with an edge at slot.
func (l *Layout) live(slot uint64, n uint64) bool {
	for d := range Directions {
		if e := l.Edge(slot, d); e.State != Absent && e.Neighbor == n {
			return true
		}
	}
	return false
}

// Quota reserves the origin side of the per-pair capacity within one slot.
// Every edge limit is the sum of the pair quotas routed over it, so a message
// admitted here has room on every hop: receivers never truncate.
type Quota struct {
	limit uint64
	used  map[uint64]uint64
}

// Quota returns an empty reservation table for one block of Shard.
func (l *Layout) Quota() *Quota {
	return &Quota{limit: l.PairMessages, used: map[uint64]uint64{}}
}

// Reserve takes one message slot toward dst, or returns ErrQuota.
func (q *Quota) Reserve(dst uint64) error {
	if q.used[dst] >= q.limit {
		return ErrQuota
	}
	q.used[dst]++
	return nil
}

// Available is the number of messages toward dst still admitted this slot.
func (q *Quota) Available(dst uint64) uint64 { return q.limit - min(q.limit, q.used[dst]) }

// Release returns a reservation, for a transaction that failed after Reserve.
func (q *Quota) Release(dst uint64) {
	if q.used[dst] > 0 {
		q.used[dst]--
	}
}

// pair is an ordered (origin, final destination) pair.
type pair struct{ origin, dst uint64 }

// checkHop verifies that a message emitted by from at global slot toward to
// follows its route: from lies on the path origin→dst and to is the next
// shard after it, which rejects detours, send-backs and forged next hops.
// From from's position i it derives the origin slot slot−i×K and requires
// both ends to exist and be active at that slot, and every shard of the path
// to be active at the slot it processes the message.
func (l *Layout) checkHop(m Envelope, from, to uint64, slot uint64) error {
	path := Path(m.Origin, m.Dst)
	i := slices.Index(path, from)
	if i < 0 || i+1 >= len(path) || path[i+1] != to || m.NextHop != to {
		return fmt.Errorf("message %d→%d off its route at hop %d→%d", m.Origin, m.Dst, from, to)
	}
	hi, back := bits.Mul64(uint64(i), l.Delay)
	if hi != 0 || back > slot {
		return fmt.Errorf("message %d→%d at hop %d, slot %d predates the origin's first slot", m.Origin, m.Dst, from, slot)
	}
	origin := slot - back
	if !l.active(m.Origin, origin) || !l.active(m.Dst, origin) {
		return fmt.Errorf("message %d→%d: origin or destination not active at origin slot %d", m.Origin, m.Dst, origin)
	}
	for j, s := range path {
		hi, d := bits.Mul64(uint64(j), l.Delay)
		at, carry := bits.Add64(origin, d, 0)
		if hi != 0 || carry != 0 {
			return fmt.Errorf("message %d→%d schedule overflows", m.Origin, m.Dst)
		}
		if !l.active(s, at) {
			return fmt.Errorf("message %d→%d: hop %d not active at slot %d", m.Origin, m.Dst, s, at)
		}
	}
	return nil
}

// countPair enforces the per-slot pair quota on a list.
func countPair(counts map[pair]uint64, m Envelope, limit uint64) error {
	k := pair{m.Origin, m.Dst}
	if counts[k] >= limit {
		return fmt.Errorf("pair %d→%d exceeds %d messages per slot", m.Origin, m.Dst, limit)
	}
	counts[k]++
	return nil
}

// Seen reports whether this shard already processed the message with ID id
// on its canonical history. Missing data must wrap ErrUnavailable.
type Seen func(id [HashSize]byte) (bool, error)

// Inbound is what one block of Shard does with its neighbor input.
type Inbound struct {
	Credits  []Envelope // Dst is Shard: credit the payload here
	Forwards []Envelope // the same messages with NextHop rewritten
}

// Inbound validates the complete lists the neighbors sent Shard K slots
// before global slot (lists[d] from direction d, already checked against the
// out roots) and splits them into credits and forwards. Lists are taken in
// ascending neighbor order (parent, left, right). Any off-route, duplicate,
// unknown or over-quota message makes the source block invalid; nothing is
// skipped or truncated. seen may be nil when there is no history yet.
func (l *Layout) Inbound(slot uint64, lists [Directions][]Envelope, seen Seen) (Inbound, error) {
	var in Inbound
	ids := map[[HashSize]byte]bool{}
	counts := map[pair]uint64{}
	for d := range Directions {
		if len(lists[d]) == 0 {
			continue
		}
		e := l.Edge(slot, d)
		if e.State != Referencing {
			return Inbound{}, fmt.Errorf("messages over direction %d without a reference at slot %d", d, slot)
		}
		for _, m := range lists[d] {
			if err := m.Validate(); err != nil {
				return Inbound{}, err
			}
			if m.Platform != l.Platform {
				return Inbound{}, fmt.Errorf("envelope of another platform")
			}
			if err := l.checkHop(m, e.Neighbor, l.Shard, e.Target); err != nil {
				return Inbound{}, err
			}
			if err := countPair(counts, m, l.PairMessages); err != nil {
				return Inbound{}, err
			}
			if ids[m.ID()] {
				return Inbound{}, fmt.Errorf("duplicate message %d/%x/%d", m.Origin, m.OriginTx[:4], m.Seq)
			}
			ids[m.ID()] = true
			if seen != nil {
				dup, err := seen(m.ID())
				if err != nil {
					return Inbound{}, err
				}
				if dup {
					return Inbound{}, fmt.Errorf("message %d/%x already processed", m.Origin, m.OriginTx[:4])
				}
			}
			if m.Dst == l.Shard {
				in.Credits = append(in.Credits, m)
				continue
			}
			f := m
			f.NextHop = NextHop(l.Shard, m.Dst)
			f.Payload = slices.Clone(m.Payload)
			in.Forwards = append(in.Forwards, f)
		}
	}
	return in, nil
}
