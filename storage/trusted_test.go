package storage

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
	pow "github.com/lengzhao/GoChainKit/protocol/powkv"
)

// verifyGate stands for a protocol whose signature verification can be made
// to fail after blocks were stored: the full decoder rejects every
// non-genesis block while reject is set; the trusted decoder never verifies.
type verifyGate struct {
	consensuscap.WorkProtocol
	genesis core.ID
	reject  *atomic.Bool
	full    *atomic.Int64
	trusted *atomic.Int64
}

func (p verifyGate) DecodeBlock(data []byte) (core.Block, error) {
	b, e := p.WorkProtocol.DecodeBlock(data)
	if e != nil {
		return nil, e
	}
	p.full.Add(1)
	if p.reject.Load() && b.ID() != p.genesis {
		return nil, errors.New("signature rejected")
	}
	return b, nil
}
func (p verifyGate) DecodeTrustedBlock(data []byte) (core.Block, error) {
	p.trusted.Add(1)
	return p.WorkProtocol.(core.TrustedDecoder).DecodeTrustedBlock(data)
}
func (p verifyGate) DecodeTrustedTransaction(data []byte) (core.Transaction, error) {
	return p.WorkProtocol.(core.TrustedDecoder).DecodeTrustedTransaction(data)
}

// GCK-18 trusted reads: local reads, admission, height queries and the bounded
// start-up check use the trusted decoder; fullBranchCheck, VerifyAll and every
// import (network or local) still verify every block in full.
func TestTrustedDecodeBoundary(t *testing.T) {
	ctx := context.Background()
	inner, _ := pow.New(pow.Config{ChainID: "trusted"})
	g, _, err := inner.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := verifyGate{WorkProtocol: inner, genesis: g.ID(), reject: new(atomic.Bool), full: new(atomic.Int64), trusted: new(atomic.Int64)}
	path := filepath.Join(t.TempDir(), "l.db")
	open := func(c KVConfig) (*KVStore, error) {
		s, err := NewKV(c, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p})
		if err != nil {
			t.Fatal(err)
		}
		return s, s.Start(ctx)
	}
	s, err := open(KVConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ids := powChain(t, p, s, 6)
	side, sr := powChild(t, p, s, ids[4], 5, "side")
	if _, err := s.Import(ctx, ids[4], side, sr); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}

	p.reject.Store(true)
	before := p.full.Load()
	for _, id := range []core.ID{ids[6], ids[1], side.ID()} {
		if _, err := s.Block(ctx, id); err != nil {
			t.Fatal("local read verified again:", err)
		}
	}
	child, _ := powChild(t, p, s, side.ID(), 6, "side")
	if err := s.AdmitBranch(ctx, side.ID(), child); err != nil {
		t.Fatal("admission verified again:", err)
	}
	if a, err := s.AncestorAt(ctx, side.ID(), 2); err != nil || a != ids[2] {
		t.Fatal(a, err)
	}
	if p.full.Load() != before {
		t.Fatalf("%d full decodes on trusted paths", p.full.Load()-before)
	}
	// A new block is always fully verified, even when it extends the head.
	next, nr := powChild(t, p, s, ids[6], 7, "main")
	if _, err := s.Import(ctx, ids[6], next, nr); err == nil {
		t.Fatal("import skipped full verification")
	}
	if err := s.VerifyAll(ctx); err == nil {
		t.Fatal("VerifyAll skipped full verification")
	}
	s.Stop(ctx)

	trusted := p.trusted.Load()
	s, err = open(KVConfig{})
	if err != nil {
		t.Fatal("bounded start verified stored blocks again:", err)
	}
	if p.trusted.Load() == trusted {
		t.Fatal("bounded start decoded no stored block")
	}
	s.Stop(ctx)
	if s, err = open(KVConfig{FullBranchCheck: true}); err == nil {
		s.Stop(ctx)
		t.Fatal("fullBranchCheck skipped full verification")
	}
	p.reject.Store(false)
	if s, err = open(KVConfig{FullBranchCheck: true}); err != nil {
		t.Fatal(err)
	}
	s.Stop(ctx)
}
