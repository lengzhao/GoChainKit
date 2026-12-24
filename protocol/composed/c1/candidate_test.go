package c1

import (
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	repl "github.com/lengzhao/GoChainKit/replication"
	"github.com/lengzhao/GoChainKit/storage"
)

func TestReactorCandidateDepth(t *testing.T) {
	for _, height := range []int{64, 65} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			peers := map[string]*link{}
			src, dst := member(t, peers, 14), member(t, peers, 0)
			ctx := dst.ctx
			tx := src.tx(0)
			first := src.add(src.genesis, false, tx)
			high := src.add(src.extend(first, 21, true), false)
			low := src.extend(src.genesis, 23, true)
			head := src.extend(low, height-23, false)
			if dst.extend(dst.extend(dst.genesis, 23, true), height-23, false) != head {
				t.Fatal("setup")
			}
			for _, m := range []*participant{src, dst} {
				must(t, m.r.batch.Refresh(ctx))
				m.check(head, m.genesis, false)
			}
			if src.view().Best != high || dst.view().Best != low {
				t.Fatal("unexpected initial scores")
			}
			deep := height > storage.DefaultMaxForkDepth
			if deep {
				checkRejectedCandidates(t, src, dst, high, low)
			}
			dst.pull(src)
			dst.pull(src)
			dst.check(head, dst.genesis, false)
			if dst.view().Best != high || dst.view().Decision.Value != "" {
				t.Fatal("missing pre-decision candidate")
			}
			_, err := dst.ledger.Block(ctx, high)
			if deep {
				if !errors.Is(err, core.ErrNotFound) {
					t.Fatal("staged tip in ordinary ledger", err)
				}
				b, err := src.ledger.Block(ctx, first)
				must(t, err)
				var side *chain.SideBranchError
				if err = dst.importer.Import(ctx, b, nil); !errors.As(err, &side) || side.Reason != chain.SideForkDepth {
					t.Fatal("ordinary deep fork admitted", err)
				}
				if _, err = dst.ledger.Transaction(ctx, tx.ID()); !errors.Is(err, core.ErrNotFound) {
					t.Fatal("premature transaction", err)
				}
				list, err := dst.pool.Candidates(ctx)
				must(t, err)
				if len(list) != 0 {
					t.Fatal("candidate polluted pool")
				}
			} else {
				must(t, err)
			}
			src.offline.Store(true)
			restartCandidateLedger(t, dst)
			if dst.view().Best != high {
				t.Fatal("lost candidate before decision")
			}
			dst.step(time.Now())
			if dst.r.batch.Signed()[0].Value != high {
				t.Fatal("lost candidate not proposed")
			}
			must(t, dst.r.batch.Accept(ctx, dst.proof(t, Position{0, Precommit}, high)))
			if deep {
				// Interrupt the certified local import after a partial prefix.
				dst.chainDB.db.at, dst.chainDB.db.committed = 4, true
				if err := dst.r.batch.Publish(ctx); !errors.Is(err, core.ErrCommitUnknown) {
					t.Fatal("lost crash", err)
				}
				dst.check(head, dst.genesis, false)
			}
			restartCandidateLedger(t, dst)
			dst.check(high, high, false)
			got, err := dst.ledger.Transaction(ctx, tx.ID())
			must(t, err)
			if got.BlockID != first {
				t.Fatal("incorrect committed transaction")
			}
			dst.reopen()
			must(t, dst.r.Start(ctx))
			dst.check(high, high, false)
			must(t, dst.ledger.VerifyAll(ctx))
		})
	}
}

func checkRejectedCandidates(t *testing.T, src, dst *participant, high, low core.ID) {
	t.Helper()
	ctx := replication.WithPeer(dst.ctx, src.name)
	path := make([]core.Block, 23)
	for i := range path {
		id, err := src.ledger.AncestorAt(ctx, high, uint64(i+1))
		must(t, err)
		path[i], err = src.ledger.Block(ctx, id)
		must(t, err)
	}
	for _, fault := range []string{"seal", "execution", "parent"} {
		bad := slices.Clone(path)
		e, err := composed.Unwrap(path[22])
		must(t, err)
		switch fault {
		case "seal":
			e.Proof[0] ^= 1
		case "execution":
			// A valid producer signature cannot certify a false state root.
			e.Header.StateRoot[0] ^= 1
			d, p, err := poa.Signing(e.Header)
			must(t, err)
			e.Proof, err = src.keys[poa.Proposer(23, 0, Members)].Sign(ctx, d, p)
			must(t, err)
		case "parent":
			bad[7] = bad[6]
		}
		bad[22], err = composed.Wrap(e)
		must(t, err)
		if err = dst.r.stage(ctx, bad); !errors.Is(err, errCandidate) {
			t.Fatal(fault, err)
		}
		if dst.view().Best != low || dst.r.batch.journal.candidateBlock(path[0].ID()) != nil {
			t.Fatal("invalid prefix retained", fault)
		}
		if _, err = dst.ledger.Block(ctx, path[0].ID()); !errors.Is(err, core.ErrNotFound) {
			t.Fatal("side effect", fault, err)
		}
	}
	// Exhaust a different peer's budget. Retrying cannot switch to ordinary
	// side admission or leave behind a partially trusted candidate.
	full := replication.WithPeer(ctx, "full")
	must(t, dst.r.budget.ReserveCandidate(full, repl.DefaultPeerSideBlocks))
	var side *chain.SideBranchError
	if err := dst.r.stage(full, path); !errors.As(err, &side) || side.Reason != chain.SidePeerQuota {
		t.Fatal("ignored peer quota", err)
	}
	if err := dst.ledger.CheckCandidateSpace(ctx, storage.DefaultMaxSideBlocks+1); !errors.As(err, &side) || side.Reason != chain.SideLimit {
		t.Fatal("ignored block budget", err)
	}
	if dst.view().Best != low {
		t.Fatal("quota rejection changed score")
	}
}

// Reopen both Bolt files and recreate the pool, importer and reactor.
// The pre-decision anchor remains the original F throughout the restart.
func restartCandidateLedger(t *testing.T, m *participant) {
	t.Helper()
	d := m.r.deps
	anchor := m.r.batch.Checkpoint().Anchor
	must(t, m.r.Stop(m.ctx))
	must(t, m.ledger.Stop(m.ctx))
	m.start()
	d.Ledger, d.Importer = m.ledger, m.importer.(BlockInstaller)
	r, err := NewReactor(ReactorConfig{RecoverAnchor: hex.EncodeToString([]byte(anchor)), Poll: "10ms"}, d)
	must(t, err)
	m.r = r
	must(t, r.Start(m.ctx))
}
