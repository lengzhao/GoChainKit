package batchbft

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/chain"
	dbcap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage"
)

func TestPendingHead(t *testing.T) {
	for _, name := range []string{"linked", "mismatch"} {
		t.Run(name, func(t *testing.T) {
			n := newNetwork(t)
			ctx := n.ctx
			prefix := n.extend(n.genesis, 20, false)
			detached := n.tx(0)
			old := n.add(prefix, false, detached)
			n.extend(old, 2, false)
			target := n.extend(prefix, 3, true)
			tip := n.add(target, false, n.tx(1))
			n.decide(target)
			n.chainDB.db.at, n.chainDB.db.committed = 1, true
			if err := n.batch.Publish(ctx); !errors.Is(err, core.ErrCommitUnknown) {
				t.Fatal(err)
			}
			n.check(tip, target, true)
			d, _, err := n.ledger.Finality(ctx)
			must(t, err)
			if name == "linked" {
				r := chain.Rewind{Shard: 1, Old: tip, Target: target}
				done, err := n.group.BeginWrite()
				must(t, err)
				func() {
					defer done()
					reject(t, n.group.ledger.CheckRewind(ctx, r))
					reject(t, n.group.ledger.Rewind(ctx, r))
				}()
				n.check(tip, target, true)
				n.restart()
				must(t, n.batch.Publish(ctx))
				must(t, n.batch.Publish(ctx))
				n.check(tip, target, false)
				list, err := n.pool.Candidates(ctx)
				must(t, err)
				if len(list) != 1 || list[0].ID() != detached.ID() {
					t.Fatal("wrong pool replay")
				}
				// Once acknowledged, an ordinary rewind down to F is legal.
				done, err = n.group.BeginWrite()
				must(t, err)
				defer done()
				must(t, n.group.ledger.CheckRewind(ctx, r))
				must(t, n.group.ledger.Rewind(ctx, r))
				n.check(target, target, false)
				return
			}

			// Both IDs descend from F. Only tip is canonical at publication.
			key := binary.BigEndian.AppendUint64(nil, 23)
			var evidence []byte
			must(t, n.chainDB.db.Update(ctx, func(w dbcap.Writer) error {
				raw, err := w.Get("decisions", key)
				if err != nil {
					return err
				}
				var p struct {
					Decision chain.Decision
					Old, New core.ID
				}
				if err = gob.NewDecoder(bytes.NewReader(raw)).Decode(&p); err != nil {
					return err
				}
				if p.New != tip || p.Old == "" {
					return core.ErrConflict
				}
				p.New = target
				var buf bytes.Buffer
				if err = gob.NewEncoder(&buf).Encode(p); err != nil {
					return err
				}
				evidence = buf.Bytes()
				return w.Put("decisions", key, evidence)
			}))
			reject(t, n.batch.Publish(ctx))
			reject(t, n.ledger.AcknowledgeDecision(ctx, d.To))
			reject(t, n.ledger.VerifyAll(ctx))
			list, err := n.pool.Candidates(ctx)
			must(t, err)
			if len(list) != 0 {
				t.Fatal("replayed stale delta")
			}
			must(t, n.ledger.Stop(ctx))
			for range 2 {
				l, err := storage.NewKV(storage.KVConfig{}, storage.KVDeps{Protocol: n.protocols[0], Backend: n.chainDB})
				must(t, err)
				reject(t, l.Start(ctx))
			}
			db, err := n.chainDB.Open(ctx)
			must(t, err)
			defer db.Close()
			must(t, db.View(ctx, func(r dbcap.Reader) error {
				raw, err := r.Get("decisions", key)
				if err != nil {
					return err
				}
				if !bytes.Equal(evidence, raw) {
					return core.ErrConflict
				}
				raw, err = r.Get("meta", []byte("finalityCursor"))
				if err != nil {
					return err
				}
				var f chain.Point
				if err = gob.NewDecoder(bytes.NewReader(raw)).Decode(&f); err != nil {
					return err
				}
				if f != d.To {
					return core.ErrConflict
				}
				return nil
			}))
		})
	}
}
