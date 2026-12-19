package system

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
)

// Candidate is the "RegisterCandidate" payload: the member that signs blocks when
// the candidate is elected. Proof is the member key's signature over
// CandidatePayload under CandidateDomain(chain): the block-signing key
// consents to this account, shard, chain and nonce, in addition to the
// account's own transaction signature.
type Candidate struct {
	Member valcap.Member
	Proof  []byte
}

// MaxCandidateProof bounds Proof before any signature suite sees it.
const MaxCandidateProof = 512

func (c *Candidate) clone() *Candidate {
	if c == nil {
		return nil
	}
	out := *c
	out.Member.Key.Bytes = bytes.Clone(c.Member.Key.Bytes)
	out.Proof = bytes.Clone(c.Proof)
	return &out
}

// CandidateDomain is the signing domain of a member's registration consent.
// chain is the shard's genesis binding, as for Domain, so a proof never
// verifies on another shard or platform; the purpose keeps it apart from
// blocks, votes and account transactions signed by the same key.
func CandidateDomain(chain core.ID) signcap.Domain {
	return signcap.Domain{Chain: chain, Purpose: "account/candidate", Version: "1"}
}

// CandidatePayload is what the member key signs: the executing shard, the
// registering account (sha256 of PublicKey), the registration's nonce and
// the member's ID and key. The nonce is consumed by the registration, so a
// proof registers once; a later registration of the same pair needs a new one.
func (t Invocation) CandidatePayload() ([]byte, error) {
	if t.Method != "RegisterCandidate" || t.Args.(*CandidatePayload).Candidate == nil || len(t.PublicKey) != ed25519.PublicKeySize || t.Nonce == 0 {
		return nil, fmt.Errorf("candidate payload needs a candidate registration with its account key and nonce")
	}
	var shard uint64
	if t.Shard != nil {
		shard = *t.Shard
	}
	sender := t.Sender()
	out := append([]byte("gochainkit/candidate/v1\x00"), binary.BigEndian.AppendUint64(nil, shard)...)
	out = append(out, sender[:]...)
	out = binary.BigEndian.AppendUint64(out, t.Nonce)
	return shardcap.AppendMembers(out, []valcap.Member{t.Args.(*CandidatePayload).Candidate.Member}), nil
}

// SignCandidate sets Candidate.Proof with the member's signer. Shard, Nonce
// and PublicKey must be final: the account signature (Sign) comes after and
// covers the proof.
func (t *Invocation) SignCandidate(ctx context.Context, member signcap.Signer, chain core.ID) error {
	if t == nil || member == nil || chain == "" {
		return fmt.Errorf("transaction, member signer and chain required")
	}
	payload, err := t.CandidatePayload()
	if err != nil {
		return err
	}
	key, err := member.PublicKey(ctx)
	if err != nil {
		return err
	}
	m := t.Args.(*CandidatePayload).Candidate.Member.Key
	if key.Algorithm != m.Algorithm || !bytes.Equal(key.Bytes, m.Bytes) {
		return fmt.Errorf("member signer key does not match the registered member key")
	}
	t.Args.(*CandidatePayload).Candidate.Proof, err = member.Sign(ctx, CandidateDomain(chain), payload)
	return err
}

// verifyCandidate checks the member's consent (account.go check).
func (e *Engine) verifyCandidate(ctx context.Context, t Invocation, chain core.ID) error {
	payload, err := t.CandidatePayload()
	if err != nil {
		return err
	}
	m := t.Args.(*CandidatePayload).Candidate.Member
	d := CandidateDomain(chain)
	if err := e.signatures.Verify(ctx, m.Key, d, payload, t.Args.(*CandidatePayload).Candidate.Proof); err != nil {
		return fmt.Errorf("invalid member proof: %w", err)
	}

	return nil
}

// CandidateState is a registered candidate.
type CandidateState struct {
	Member valcap.Member `json:"member"`
	// Registered is the slot of registration; Resigned the slot of
	// resignation, zero while standing.
	Registered uint64 `json:"registered"`
	Resigned   uint64 `json:"resigned,omitempty"`
}

// register records a candidate and its self-stake. An address registers
// again, and a member ID or key is registered again, only after the former
// candidacy fully exited (exited): nothing of the old vault carries over.
func (e *Engine) register(ctx context.Context, st store, c assetcap.Address, t Invocation, slot uint64) (assetcap.Shares, error) {
	if t.Amount() != e.election().MinSelfStake {
		return assetcap.Shares{}, fmt.Errorf("self-stake %s must equal the registration bond %s", t.Amount(), e.election().MinSelfStake)
	}
	old, again, err := readCandidate(ctx, st, c)
	if err != nil {
		return assetcap.Shares{}, err
	}
	if again {
		if err := exited(ctx, st, c, old); err != nil {
			return assetcap.Shares{}, fmt.Errorf("candidate already registered: %w", err)
		}
	}
	m := t.Args.(*CandidatePayload).Candidate.Member
	for _, k := range memberKeys(m) {
		v, ok, err := st.Get(ctx, k)
		if err != nil {
			return assetcap.Shares{}, err
		}
		if ok && !bytes.Equal(v, c[:]) {
			holder := assetcap.Address(v)
			prev, found, err := readCandidate(ctx, st, holder)
			if err != nil {
				return assetcap.Shares{}, err
			}
			if !found {
				return assetcap.Shares{}, fmt.Errorf("corrupt member index")
			}
			// An index entry is stale once its holder re-registered with
			// another identity; the state has no deletes, so it is overwritten.
			if holds(prev.Member, m) {
				if err := exited(ctx, st, holder, prev); err != nil {
					return assetcap.Shares{}, fmt.Errorf("member ID or key already registered: %w", err)
				}
			}
		}
		if err := st.Set(ctx, k, c[:]); err != nil {
			return assetcap.Shares{}, err
		}
	}
	if err := st.Set(ctx, candidateKey(c), CandidateState{Member: m, Registered: slot}.encode()); err != nil {
		return assetcap.Shares{}, err
	}
	if !again {
		list, _, err := st.Get(ctx, candidatesKey)
		if err != nil {
			return assetcap.Shares{}, err
		}
		if err := st.Set(ctx, candidatesKey, append(bytes.Clone(list), c[:]...)); err != nil {
			return assetcap.Shares{}, err
		}
	}
	return depositInto(ctx, st, c, c, t.Amount())
}

// holds reports whether x and m share the member ID or the key.
func holds(x, m valcap.Member) bool {
	return x.ID == m.ID || x.Key.Algorithm == m.Key.Algorithm && bytes.Equal(x.Key.Bytes, m.Key.Bytes)
}

func memberKeys(m valcap.Member) []string {
	return []string{memberIDKey(m.ID), memberKeyKey(m.Key.Bytes, m.Key.Algorithm)}
}

// exited reports why candidate c (state s) has not fully exited, nil once it
// has: it resigned, its member is neither in the current nor in the locked
// next roster, and its vault is settled, i.e. every holder redeemed every
// share (no active shares, no open withdrawal ticket, no balance). Until
// then the address, member ID and key stay bound to the old candidacy.
func exited(ctx context.Context, st getter, c assetcap.Address, s CandidateState) error {
	if s.Resigned == 0 {
		return fmt.Errorf("candidate %x is standing", c[:8])
	}
	g, err := shardcap.ReadGoverned(ctx, st.Get)
	if err != nil {
		return err
	}
	if inRoster(g, s.Member) {
		return fmt.Errorf("candidate %x is in the current or locked roster", c[:8])
	}
	v, err := readVault(ctx, st, c)
	if err != nil {
		return err
	}
	if !v.Pending.IsZero() {
		return fmt.Errorf("candidate %x vault has %s shares in open withdrawal tickets", c[:8], v.Pending)
	}
	if !v.Total.IsZero() || !v.Balance.IsZero() {
		return fmt.Errorf("candidate %x vault keeps %s active shares and balance %s", c[:8], v.Total, v.Balance)
	}
	return nil
}

// inRoster reports whether m signs in the current or the locked next set.
func inRoster(g shardcap.Governed, m valcap.Member) bool {
	for _, set := range [][]valcap.Member{g.Members, g.Pending} {
		for _, x := range set {
			if holds(x, m) {
				return true
			}
		}
	}
	return false
}
