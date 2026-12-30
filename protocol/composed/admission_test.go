package composed_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/core"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	btc "github.com/lengzhao/GoChainKit/model/bitcoin"
	"github.com/lengzhao/GoChainKit/model/evm"
	"github.com/lengzhao/GoChainKit/model/utxo"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	pow "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

func powProtocol(t *testing.T, engine model.Engine) *composed.WorkProtocol {
	t.Helper()
	clock := func() time.Time { return time.Unix(1700000010, 0) }
	rule, err := pow.New(pow.Config{RetargetInterval: 100, TargetSpacing: 10, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	p, err := composed.NewPoW(composed.Config{Network: engine.Protocol().Network, GenesisTime: 1700000000, Clock: clock}, engine, rule, rule)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// mineOn builds, seals and imports one block on head, then removes its
// transactions from the pool as the coordinator would.
func mineOn(t *testing.T, p *composed.WorkProtocol, n *composedNode) core.Block {
	t.Helper()
	ctx := context.Background()
	head, err := n.ledger.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	block, r, err := n.builder.Build(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	if block, err = p.Seal(ctx, block); err != nil {
		t.Fatal(err)
	}
	r.BlockID = block.ID()
	if _, err = n.ledger.Import(ctx, head, block, r); err != nil {
		t.Fatal(err)
	}
	txs, err := p.Transactions(block)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]core.ID, len(txs))
	for i, tx := range txs {
		ids[i] = tx.ID()
	}
	if err = n.pool.Remove(ctx, ids); err != nil {
		t.Fatal(err)
	}
	return block
}

func admit(t *testing.T, p core.AdmissionChecker, n *composedNode, tx core.Transaction) (core.Admission, error) {
	t.Helper()
	ctx := context.Background()
	head, err := n.ledger.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := n.ledger.Block(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	s, err := n.ledger.Snapshot(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	return p.CheckAdmission(ctx, n.ledger, b, s, tx)
}

func poolIDs(t *testing.T, pool core.Mempool) map[core.ID]bool {
	t.Helper()
	txs, err := pool.Candidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[core.ID]bool{}
	for _, tx := range txs {
		out[tx.ID()] = true
	}
	return out
}

func TestEVMAdmissionNonceAndFunds(t *testing.T) {
	ctx := context.Background()
	key, _ := crypto.ToECDSA(bytes.Repeat([]byte{1}, 32))
	poor, _ := crypto.ToECDSA(bytes.Repeat([]byte{3}, 32))
	owner := crypto.PubkeyToAddress(key.PublicKey)
	e, err := evm.New(evm.Config{Network: "native-evm", ChainID: "1337", BaseFee: "1", GasLimit: 1000000, Allocations: map[string]evm.Account{owner.Hex(): {Balance: "1000000"}}})
	if err != nil {
		t.Fatal(err)
	}
	p := powProtocol(t, e)
	n := startNode(t, p, t.TempDir())
	recipient := common.Address{2}
	tx := func(signer *ecdsa.PrivateKey, nonce uint64, value int64) core.Transaction {
		t.Helper()
		raw, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: nonce, To: &recipient, Value: big.NewInt(value), Gas: 21000, GasPrice: big.NewInt(2)}), types.LatestSignerForChainID(big.NewInt(1337)), signer)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := raw.MarshalBinary()
		decoded, err := e.DecodeTransaction(data)
		if err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	first := tx(key, 0, 7)
	a, err := admit(t, p, n, first)
	if err != nil || a.Deferred || a.Sender != string(owner.Bytes()) {
		t.Fatal("funded next nonce", a, err)
	}
	if a, err = admit(t, p, n, tx(key, 5, 7)); err != nil || !a.Deferred || a.Gap != 5 {
		t.Fatal("future nonce", a, err)
	}
	if a, err = admit(t, p, n, tx(key, 0, 1000000)); err != nil || !a.Deferred {
		t.Fatal("value beyond balance must wait for funds", a, err)
	}
	if a, err = admit(t, p, n, tx(poor, 0, 1)); err != nil || !a.Deferred {
		t.Fatal("unfunded sender", a, err)
	}
	if err = n.pool.Add(ctx, first); err != nil {
		t.Fatal(err)
	}
	later := tx(key, 2, 7)
	if err = n.pool.Add(ctx, later); err != nil {
		t.Fatal(err)
	}
	if err = n.pool.Add(ctx, tx(key, 1000, 7)); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("nonce beyond pool window admitted", err)
	}
	mineOn(t, p, n)
	if _, err = admit(t, p, n, tx(key, 0, 8)); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("consumed nonce admitted", err)
	}
	if err = n.pool.Add(ctx, tx(key, 0, 9)); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("pool admitted consumed nonce", err)
	}
	if ids := poolIDs(t, n.pool); len(ids) != 1 || !ids[later.ID()] {
		t.Fatal("pool after block", ids)
	}
	// Calldata raises intrinsic gas above the 21000 limit: refused for good.
	raw, err := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: 1, To: &recipient, Data: []byte{1}, Gas: 21000, GasPrice: big.NewInt(2)}), types.LatestSignerForChainID(big.NewInt(1337)), key)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := raw.MarshalBinary()
	short, err := e.DecodeTransaction(data)
	if err != nil {
		t.Fatal(err)
	}
	if err = n.pool.Add(ctx, short); err == nil || errors.Unwrap(err) != core.ErrInvalidTransaction {
		t.Fatal("pool admitted gas below intrinsic", err)
	}
}

func TestBitcoinAdmissionSpentAndUnknownInputs(t *testing.T) {
	ctx := context.Background()
	key, _ := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{1}, 32))
	script, err := txscript.NewScriptBuilder().AddData(key.PubKey().SerializeCompressed()).AddOp(txscript.OP_CHECKSIG).Script()
	if err != nil {
		t.Fatal(err)
	}
	e, err := btc.New(btc.Config{Network: "native-bitcoin", GenesisTime: 1700000000, Allocations: []btc.Allocation{{Value: 100000, Script: script}}})
	if err != nil {
		t.Fatal(err)
	}
	p := powProtocol(t, e)
	n := startNode(t, p, t.TempDir())
	spend := func(point wire.OutPoint, value int64) core.Transaction {
		t.Helper()
		raw := wire.NewMsgTx(2)
		raw.AddTxIn(wire.NewTxIn(&point, nil, nil))
		raw.AddTxOut(wire.NewTxOut(value, script))
		sig, err := txscript.RawTxInSignature(raw, 0, script, txscript.SigHashAll, key)
		if err != nil {
			t.Fatal(err)
		}
		raw.TxIn[0].SignatureScript, _ = txscript.NewScriptBuilder().AddData(sig).Script()
		var buf bytes.Buffer
		if err = raw.Serialize(&buf); err != nil {
			t.Fatal(err)
		}
		tx, err := e.DecodeTransaction(buf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	coin := e.GenesisOutpoints()[0]
	first := spend(coin, 90000)
	if a, err := admit(t, p, n, first); err != nil || a.Deferred {
		t.Fatal("spendable genesis output", a, err)
	}
	if _, err := admit(t, p, n, spend(coin, 200000)); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("overspend admitted", err)
	}
	unknown := spend(wire.OutPoint{Hash: [32]byte{7}}, 1)
	if a, err := admit(t, p, n, unknown); err != nil || !a.Deferred {
		t.Fatal("unknown input must be deferred", a, err)
	}
	if err := n.pool.Add(ctx, first); err != nil {
		t.Fatal(err)
	}
	conflict := spend(coin, 80000)
	if err := n.pool.Add(ctx, conflict); err != nil {
		t.Fatal("conflicting spend is executable at head", err)
	}
	if err := n.pool.Remove(ctx, []core.ID{conflict.ID()}); err != nil {
		t.Fatal(err)
	}
	mineOn(t, p, n)
	if _, err := admit(t, p, n, conflict); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("spend of a spent output admitted", err)
	}
}

// TestPropagatedFloodBoundedByStatefulAdmission floods a stateless peer with
// never-executable and invalid UTXO spends. Sync relays them to a stateful
// node, which admits at most maxDeferred of them and none of the invalid ones,
// and still accepts a real payment.
func TestPropagatedFloodBoundedByStatefulAdmission(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	owner := asset.AddressOf(key.Public().(ed25519.PublicKey))
	e, err := utxo.New(utxo.Config{Network: "flood-utxo", Allocations: []assetcap.Allocation{{Address: owner, Amount: assetcap.Units(100)}}})
	if err != nil {
		t.Fatal(err)
	}
	p := powProtocol(t, e)
	dir := t.TempDir()
	attacker := startNodeWith(t, p, filepath.Join(dir, "attacker"), mempool.MemoryConfig{MaxTransactions: 400, MaxBytes: 8 << 20}, false)
	victim := startNodeWith(t, p, filepath.Join(dir, "victim"), mempool.MemoryConfig{MaxTransactions: 20, MaxBytes: 1 << 20, MaxDeferred: 5}, true)
	spend := func(signer ed25519.PrivateKey, input utxo.Outpoint, amount uint64) core.Transaction {
		raw := utxo.Transaction{Network: "flood-utxo", Inputs: []utxo.Input{{Previous: input}}, Outputs: []utxo.Output{{To: assetcap.Address{1}, Amount: amount}}}
		if err := raw.Sign(t.Context(), signertest.Local(signer)); err != nil {
			t.Fatal(err)
		}
		tx, err := utxo.Wrap(raw)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	invalid := map[core.ID]bool{}
	for i := range 200 {
		spammer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(i), byte(i >> 8), 9}, 11)[:32])
		tx := spend(spammer, utxo.Outpoint{TransactionID: [32]byte{byte(i), byte(i >> 8), 1}}, 1)
		if i%4 == 0 {
			// Signed by a stranger over a real output: permanently invalid.
			tx = spend(spammer, e.GenesisOutpoints()[0], uint64(i+1))
			invalid[tx.ID()] = true
		}
		if err := attacker.pool.Add(ctx, tx); err != nil {
			t.Fatal(fmt.Errorf("stateless pool: %w", err))
		}
	}
	if err := victim.network.Connect(ctx, attacker.network.Addresses()[0]); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return len(poolIDs(t, victim.pool)) == 5 })
	time.Sleep(200 * time.Millisecond) // several more sync rounds
	ids := poolIDs(t, victim.pool)
	if len(ids) != 5 {
		t.Fatal("propagated deferred entries exceeded maxDeferred", len(ids))
	}
	for id := range ids {
		if invalid[id] {
			t.Fatal("propagated invalid transaction admitted")
		}
	}
	payment := spend(key, e.GenesisOutpoints()[0], 90)
	if err := victim.pool.Add(ctx, payment); err != nil {
		t.Fatal("flood blocked an executable payment", err)
	}
	if ids := poolIDs(t, victim.pool); !ids[payment.ID()] {
		t.Fatal("payment evicted")
	}
	block := mineOn(t, p, victim)
	txs, err := p.Transactions(block)
	if err != nil || len(txs) != 1 || txs[0].ID() != payment.ID() {
		t.Fatal("payment not mined past the flood", len(txs), err)
	}
}
