package batchbft

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/signing"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
)

const namespace = "batchbft/v1"

var (
	errDuplicate = errors.New("BatchBFT event already recorded")
	ErrConflict  = errors.New("conflicting BatchBFT decisions")
	ErrRecover   = errors.New("reopen BatchBFT journal before continuing")
)

type Deps struct {
	DB      storage.Database // caller-owned, dedicated BatchBFT namespace, durable atomic updates
	Signer  signer.Signer
	History HistoryVerifier
}

type Journal struct {
	ns        string
	progress  func(Status, Proof) // synchronous after commit, must not reenter the journal
	mu        sync.Mutex
	deps      Deps
	committee *Committee
	member    uint8
	head      []byte
	state     state
	failed    bool
	batch     bool // Batch requires complete histories for local proposals
}

// The head binds the instance, signer and ordered event bytes. Never silently
// initialize a lost journal. A separate trusted bootstrap calls Create once.
func Create(ctx context.Context, c *Committee, d Deps) (*Journal, error) {
	return openLog(ctx, c, d, true, standaloneLog)
}

func Recover(ctx context.Context, c *Committee, d Deps) (*Journal, error) {
	return openLog(ctx, c, d, false, standaloneLog)
}

type logMode uint8

const (
	standaloneLog logMode = iota
	batchLog
	hostLog
)

func openLog(ctx context.Context, c *Committee, d Deps, create bool, mode logMode) (*Journal, error) {
	batch := mode != standaloneLog
	managed := mode == hostLog
	if c == nil || capability.IsNil(d.DB) || (!batch && capability.IsNil(d.Signer)) || d.History == nil {
		return nil, errors.New("missing BatchBFT dependency")
	}
	// Members is outside the signable range. Binding it into the seed
	// prevents reopening an observer's history as a signer's empty log.
	j := &Journal{ns: namespace, batch: batch, deps: d, committee: c, member: Members}
	var err error
	if !capability.IsNil(d.Signer) {
		key, err := d.Signer.PublicKey(ctx)
		if err != nil {
			return nil, err
		}
		for i, k := range c.keys {
			if key.Algorithm == k.Algorithm && bytes.Equal(key.Bytes, k.Bytes) {
				j.member = uint8(i)
				break
			}
		}
		if j.member == Members && !managed {
			return nil, errors.New("unauthorized BatchBFT signer")
		}
	}
	// A single host owns the database. Select the signer against the original
	// committee even on recovery. The seed prevents changing roles mid-batch.
	if managed {
		j.ns = fmt.Sprintf("%s/%d", namespace, c.point.F)
		if j.member == Members {
			j.deps.Signer = nil
		}
	}
	j.state = state{Status: Status{Floor: Position{0, Proposal}}, rows: map[Position]*row{}, histories: map[core.ID]history{}}
	seed := sha256.Sum256(append(c.id[:], j.member))
	j.head = binary.BigEndian.AppendUint64(seed[:], 0)
	if create {
		err = d.DB.Update(ctx, func(w storage.Writer) error {
			exists, e := w.HasNamespace(j.ns)
			if e != nil {
				return e
			}
			if exists {
				return errors.New("BatchBFT journal already exists")
			}
			if e = w.CreateNamespace(j.ns); e != nil {
				return e
			}
			if managed {
				if c.point.F == 0 {
					if e = w.CreateNamespace(cursorNS); e != nil {
						return e
					}
				}
				if e = w.Put(cursorNS, []byte("anchor"), []byte(c.point.Anchor)); e != nil {
					return e
				}
			}
			return w.Put(j.ns, []byte("head"), j.head)
		})
	} else {
		err = d.DB.View(ctx, func(r storage.Reader) error {
			head, e := r.Get(j.ns, []byte("head"))
			if e != nil {
				return e
			}
			var index uint64
			e = r.Scan(j.ns, []byte("e"), func(k, raw []byte) error {
				index++
				if !bytes.Equal(k, eventKey(index)) {
					return errors.New("gap in BatchBFT journal")
				}
				var rec event
				if err := wirecodec.Unmarshal(raw, &rec); err != nil {
					return err
				}
				if err := j.apply(ctx, rec); err != nil {
					return fmt.Errorf("BatchBFT event %d: %w", index, err)
				}
				j.head = nextHead(j.head, raw, index)
				return nil
			})
			if e != nil {
				return e
			}
			if !bytes.Equal(j.head, head) {
				return errors.New("BatchBFT journal binding or integrity mismatch")
			}
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	return j, nil
}

func eventKey(n uint64) []byte { return binary.BigEndian.AppendUint64([]byte("e"), n) }

func nextHead(head, raw []byte, n uint64) []byte {
	h := sha256.New()
	h.Write(head)
	h.Write(raw)
	return binary.BigEndian.AppendUint64(h.Sum(nil), n)
}

type event struct {
	Kind  string
	Vote  Vote
	Proof Proof
	Body  string
	Value core.ID
	Round uint64
}

// apply is shared by online writes and recovery. All rejection paths precede
// mutation. A failed append invalidates the in-memory view until recovery.
func (j *Journal) apply(ctx context.Context, e event) error {
	s := &j.state
	v := e.Vote
	switch e.Kind {
	case "reserve":
		if v.Member != j.member {
			return errors.New("wrong signing identity")
		}
		if _, _, err := j.committee.message(v.Ballot); err != nil {
			return err
		}
		// Validate at the original reservation, never against later
		// histories or POLs when resuming a durable intent.
		if j.batch && v.Phase == Proposal {
			expected, err := s.proposalValue()
			if err != nil || v.Value != expected {
				return errors.New("proposal violates validated history or POL")
			}
		}
		return s.reserve(v.Ballot)
	case "signed":
		if s.Pending != v.Ballot || s.Decision.Value != "" {
			return errors.New("missing BatchBFT signing intent")
		}
		if err := j.committee.Verify(ctx, v); err != nil {
			return err
		}
		s.signed = append(s.signed, v)
		s.advance(Position{v.Round, v.Phase + 1})
		s.receive(v)
	case "receive":
		if err := j.committee.Verify(ctx, v); err != nil {
			return err
		}
		if s.known(v) {
			return errDuplicate
		}
		s.receive(v)
	case "proof":
		if err := j.committee.VerifyProof(ctx, e.Proof); err != nil {
			return err
		}
		changed := false
		for _, vote := range e.Proof {
			if !s.known(vote) {
				s.receive(vote)
				changed = true
			}
		}
		if !changed {
			return errDuplicate
		}
	case "expire":
		return s.expire(e.Round)
	case "candidate":
		if err := j.applyCandidate(ctx, e); err != nil {
			return err
		}
	case "history":
		id, score, err := j.deps.History.VerifyHistory(ctx, j.committee.point, []byte(e.Body))
		if err != nil {
			return err
		}
		if id == "" || id != e.Value || score > j.committee.point.H-j.committee.point.F ||
			s.Decision.Value != "" && s.Decision.Value != id {
			return errors.New("wrong BatchBFT history")
		}
		if old, exists := s.histories[id]; exists {
			if old.body == e.Body && old.score == score {
				return errDuplicate
			}
			return errors.New("different history already recorded")
		}
		s.keepHistory(id, history{e.Body, score})
	case "install":
		if s.Decision.Value == "" || s.Decision.Value != e.Value || s.Conflict.Value != "" {
			return errors.New("no matching BatchBFT decision")
		}
		if _, ok := s.histories[e.Value]; !ok {
			return errors.New("missing decided history")
		}
		if s.Installed {
			return errDuplicate
		}
		s.Installed = true
	default:
		return errors.New("unknown BatchBFT event")
	}
	// Derive late locks as part of the triggering event, including on replay.
	s.reconcileLock()
	return nil
}

func (j *Journal) append(ctx context.Context, e event) (Vote, error) {
	if j.failed {
		return Vote{}, ErrRecover
	}
	if j.state.Conflict.Value != "" {
		return Vote{}, ErrConflict
	}
	// Only a signing completion needs the key. Serialize it with the head
	// check so even a second recovered handle cannot sign past a decision.
	if e.Kind != "signed" {
		if err := j.apply(ctx, e); err != nil {
			if err == errDuplicate {
				return Vote{}, nil
			}
			return Vote{}, err
		}
	}
	// Also fail closed if a dependency panics during the transaction.
	j.failed = true
	var next []byte
	err := j.deps.DB.Update(ctx, func(w storage.Writer) error {
		head, err := w.Get(j.ns, []byte("head"))
		if err != nil {
			return err
		}
		if !bytes.Equal(head, j.head) {
			return ErrRecover
		}
		if e.Kind == "signed" {
			if j.state.Pending != e.Vote.Ballot || j.state.Decision.Value != "" {
				return ErrRecover
			}
			d, p, err := j.committee.message(e.Vote.Ballot)
			if err != nil {
				return err
			}
			sig, err := signing.Member(ctx, j.deps.Signer, j.committee.verify, j.committee.keys[j.member], d, p)
			if err != nil {
				return err
			}
			e.Vote.Signature = string(sig)
			if err = j.apply(ctx, e); err != nil {
				return err
			}
		}
		raw, err := wirecodec.Marshal(e)
		if err != nil {
			return err
		}
		n := binary.BigEndian.Uint64(head[sha256.Size:]) + 1
		next = nextHead(head, raw, n)
		if err = w.Put(j.ns, eventKey(n), raw); err != nil {
			return err
		}
		return w.Put(j.ns, []byte("head"), next)
	})
	if err != nil {
		return Vote{}, err
	}
	j.head = next
	j.failed = false
	j.reportProgress()
	if j.state.Conflict.Value != "" {
		return Vote{}, ErrConflict
	}
	return e.Vote, nil
}

// Called before registration or with mu held. Report the durable decision
// even if publication or the next timer tick never happens.
func (j *Journal) reportProgress() {
	if j.progress == nil {
		return
	}
	d := j.state.Decision
	var proof Proof
	if d.Value != "" {
		proof = j.state.rows[Position{d.Round, Precommit}].proof(d.Value)
	}
	j.progress(j.state.Status, proof)
}
