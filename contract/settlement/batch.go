// Package settlement prepares an entire shard's due transitions before block execution.
package settlement

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"sort"

	q "github.com/lengzhao/GoChainKit/contract/buildqueue"
)

var ErrInvalid = errors.New("invalid settlement input")
var ErrQuota = errors.New("due batch full")

type Limits struct{ Work, ABI uint64 }
type Publication struct {
	TxID, Address string
	Job           q.Record
	Height        uint64
	Reserve       Limits
}
type Pending struct {
	Publication
	Window, Due uint64
}

// Batch is owned by one branch and height. Use a fresh batch when replaying.
type Batch struct {
	height  uint64
	used    Limits
	entries []Pending
}

func Schedule(p Publication, window *uint64) (Pending, error) {
	d := uint64(30)
	if window != nil {
		d = *window
	}
	r := p.Job
	if d == 0 || p.Height > math.MaxUint64-d || p.TxID == "" || p.Address == "" || p.Reserve.Work == 0 || p.Reserve.ABI == 0 || r.Attempt == "" || r.Source == "" || r.Key.Compiler == "" || r.Key.Runtime == "" || r.Confirmed != (q.Proof{}) || fmt.Sprintf("%x", sha256.Sum256([]byte(r.Source))) != r.Key.SourceSHA256 {
		return Pending{}, ErrInvalid
	}
	return Pending{p, d, p.Height + d}, nil
}
func New(height uint64) *Batch { return &Batch{height: height} }

// Add checks the combined reservations even when windows change.
func (b *Batch) Add(p Pending, limit Limits) error {
	expected, err := Schedule(p.Publication, &p.Window)
	if err != nil || expected != p || p.Due != b.height {
		return ErrInvalid
	}
	for _, old := range b.entries {
		if old.TxID == p.TxID || old.Address == p.Address || old.Job.Attempt == p.Job.Attempt {
			return ErrInvalid
		}
	}
	if b.used.Work > limit.Work || p.Reserve.Work > limit.Work-b.used.Work || b.used.ABI > limit.ABI || p.Reserve.ABI > limit.ABI-b.used.ABI {
		return ErrQuota
	}
	b.entries = append(b.entries, p)
	b.used.Work += p.Reserve.Work
	b.used.ABI += p.Reserve.ABI
	return nil
}

type Code uint8

const (
	Syntax Code = iota + 1
	Type
	Policy
)

// Resolve must return only compiler-certified codes. Local faults are errors.
type Resolve func(q.Record) (q.Result, Code, error)
type Transition struct {
	Pending   Pending
	Rejection Code // zero means Active
	Proof     q.Proof
	ABI       []byte
}

// Prepare returns no writes on any error. Apply all transitions and delete
// their due keys in the caller's block transaction before processing inputs.
func (b *Batch) Prepare(height uint64, resolve Resolve) ([]Transition, error) {
	if height != b.height || resolve == nil {
		return nil, ErrInvalid
	}
	entries := append([]Pending(nil), b.entries...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].TxID < entries[j].TxID })
	out := make([]Transition, 0, len(entries))
	for _, p := range entries {
		v, c, err := resolve(p.Job)
		if err != nil {
			return nil, fmt.Errorf("publication %s: %w", p.TxID, err)
		}
		t := Transition{Pending: p, Rejection: c}
		switch c {
		case Syntax, Type, Policy:
			if v.Proof != (q.Proof{}) || len(v.Package)+len(v.ABIBytes) != 0 {
				return nil, ErrInvalid
			}
		case 0:
			if len(v.ABIBytes) == 0 || uint64(len(v.ABIBytes)) > p.Reserve.ABI {
				return nil, ErrInvalid
			}
			if err := q.VerifyResult(v); err != nil {
				return nil, err
			}
			t.Proof = v.Proof
			t.ABI = bytes.Clone(v.ABIBytes)
		default:
			return nil, ErrInvalid
		}
		out = append(out, t)
	}
	return out, nil
}

// Index is a single-writer branch-local projection of pending state.
// Rebuild from the selected parent after a fork or aborted block.
type Index map[uint64]*Batch

func (idx Index) Insert(p Pending, limit Limits) error {
	if idx == nil {
		return ErrInvalid
	}
	b := idx[p.Due]
	if b == nil {
		b = New(p.Due)
	}
	if err := b.Add(p, limit); err != nil {
		return err
	}
	idx[p.Due] = b
	return nil
}

// Settle consumes the bucket only on success. Use on consecutive heights,
// including blocks without transactions. Discard the index on block failure.
func (idx Index) Settle(height uint64, resolve Resolve) ([]Transition, error) {
	if idx == nil || resolve == nil {
		return nil, ErrInvalid
	}
	b := idx[height]
	if b == nil {
		return nil, nil
	}
	out, err := b.Prepare(height, resolve)
	if err == nil {
		delete(idx, height)
	}
	return out, err
}
