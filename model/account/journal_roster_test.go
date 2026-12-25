package account_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/storage/journal"
)

type rosterFault struct {
	core.StateReader
	key string
	err error
}

func (r rosterFault) Get(ctx context.Context, key []byte) ([]byte, error) {
	if string(key) == r.key && r.err != nil {
		return nil, r.err
	}
	return r.StateReader.Get(ctx, key)
}

func TestJournalRoster(t *testing.T) {
	ctx := context.Background()
	rt, err := contract.Open(ctx, contract.Config{CacheDir: t.TempDir(), Timeout: testTimeout})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop(ctx)
	j, err := journal.New(journal.Config{})
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	e, err := newBoundEngine(account.Config{Network: account.ShardNetwork(xPlatform[:], 1),
		Allocations: []assetcap.Allocation{{Address: asset.AddressOf(key.Public().(ed25519.PublicKey)), Amount: assetcap.Units(funds)}},
		Shard:       &account.ShardConfig{Platform: xPlatform[:], ID: 1, Election: &system.ElectionConfig{TermSlots: 240, Seats: 21, MinSelfStake: assetcap.Units(100)}},
		Contracts:   &account.ContractConfig{Runtime: rt, Journals: j}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ms []validator.Member
	for i := range 21 {
		k := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(i + 1)}, 32))
		ms = append(ms, validator.Member{ID: core.ID(fmt.Sprint(i)), Key: signer.PublicKey{Algorithm: account.KeyAlgorithm, Bytes: k[32:]}})
	}

	c := &shardChain{t: t, id: 1, engine: e, state: s, key: key, slot: 240}
	pkg := compile(t, `package contract
import "github.com/lengzhao/vm/contractapi"
func Roster() ([]byte,error) { return contractapi.CallAs[[]byte]("go:2","GetElection") }
`)
	addr, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	deploy := []core.Transaction{c.deploy(pkg)}
	execute := func(key string, fault error, txs []core.Transaction, inputs ...shardcap.Envelope) (model.Transition, error) {
		env := c.env(inputs...)
		env.block.Layout.Delay = 60
		return e.ExecuteInContext(ctx, rosterFault{core.NewMapState(s, ""), key, fault}, txs, env)
	}
	failed := func(t *testing.T, out model.Transition, err, cause error) {
		t.Helper()
		if !errors.Is(err, cause) || out.Writes != nil || out.Deletes != nil || out.Receipts != nil || out.Effects != nil {
			t.Errorf("want empty transition and %v, got writes=%d receipts=%d err=%v", cause, len(out.Writes), len(out.Receipts), err)
		}
	}
	active := shardcap.EncodeActive(1, ms)
	activated := func(t *testing.T, out model.Transition, err error) {
		t.Helper()
		if err != nil || !bytes.Equal(out.Writes[shardcap.MembersKey], active) || !bytes.Equal(out.Writes[shardcap.PendingKey], shardcap.NoPending) {
			t.Fatalf("activation failed: active=%d pending=%d err=%v", len(out.Writes[shardcap.MembersKey]), len(out.Writes[shardcap.PendingKey]), err)
		}
	}
	// A genuinely absent pending set leaves the roster alone.
	miss := fmt.Errorf("snapshot: %w", errors.Join(core.ErrNotFound, core.ErrNotFound))
	out, err := execute(shardcap.PendingKey, miss, deploy)
	if err != nil || out.Writes[shardcap.MembersKey] != nil || out.Writes[shardcap.PendingKey] != nil || receipts(t, deploy, out)[0].Status != account.StatusSuccess {
		t.Fatal("missing pending", err)
	}
	s[shardcap.PendingKey] = shardcap.EncodePending(1, 240, ms)
	out, err = execute(shardcap.MembersKey, miss, deploy)
	activated(t, out, err)
	s[shardcap.MembersKey] = shardcap.EncodeActive(0, append(ms[1:], ms[0]))
	ioErr := errors.New("snapshot I/O")
	mixed := fmt.Errorf("snapshot: %w", errors.Join(miss, ioErr))
	for _, key := range []string{shardcap.MembersKey, shardcap.PendingKey} {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"io", ioErr}, {"mixed", mixed}, {"local", &replication.LocalServiceError{Cause: core.ErrNotFound}},
			{"cancel", context.Canceled}, {"mixed-cancel", errors.Join(miss, context.Canceled)},
		} {
			t.Run(key+"/"+tc.name, func(t *testing.T) {
				for _, txs := range [][]core.Transaction{nil, deploy} {
					out, err := execute(key, tc.err, txs)
					failed(t, out, err, tc.err)
				}
			})
		}
	}
	// Retry the same signed transaction on the same parent after recovery.
	out, err = execute("", nil, deploy)
	activated(t, out, err)
	if r := receipts(t, deploy, out)[0]; r.Status != account.StatusSuccess || r.Contract != string(addr) {
		t.Fatal(r)
	}

	// Deploy one slot earlier on a separate branch so the same VM can
	// query the pending roster and receive a message at the boundary.
	c.slot = 239
	out, err = execute("", nil, deploy)
	if err != nil {
		t.Fatal(err)
	}
	c.commit(out)
	s = c.state
	c.slot = 240
	msg := callEnvelope(2, 1, 1, 0, addr, "Roster")
	t.Run("inbound", func(t *testing.T) {
		out, err := execute(shardcap.PendingKey, mixed, nil, msg)
		failed(t, out, err, ioErr)
		out, err = execute("", nil, nil, msg)
		activated(t, out, err)
		c.commit(out)
		if r, ok := c.result(msg); !ok || r.Status != account.CallSuccess {
			t.Fatal(r, ok)
		}
	})
	native := system.Election.MustCall("GetElection", nil)
	native.GasLimit = 200000
	input, err := contract.EncodeCall("Roster")
	if err != nil {
		t.Fatal(err)
	}
	target, err := account.ContractAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]account.Call{"native": native, "nested": account.EncodedCall(target, input, 200000)} {
		t.Run("query-"+name, func(t *testing.T) {
			for _, fault := range []error{ioErr, mixed, &replication.LocalServiceError{Cause: core.ErrNotFound}, errors.Join(miss, context.Canceled), nil} {
				r, err := e.QueryCall(ctx, rosterFault{core.NewMapState(s, ""), shardcap.PendingKey, fault}, c.env(), call)
				if fault == nil {
					if err != nil || r.Status != account.StatusSuccess || len(r.Output) == 0 {
						t.Fatal("query after recovery", r.Status, err)
					}
				} else if !errors.Is(err, fault) || r.Status == account.StatusSuccess || len(r.Output) != 0 {
					t.Errorf("query lost %v: status=%v err=%v", fault, r.Status, err)
				}
			}
		})
	}
}
