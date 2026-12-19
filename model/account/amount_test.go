package account

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
)

var (
	two64 = assetcap.AmountFromParts(1, 0)
	big   = assetcap.AmountFromParts(1<<36, 7) // 2^100 + 7
)

func add(t *testing.T, a, b assetcap.Amount) assetcap.Amount {
	t.Helper()
	v, err := a.Add(b)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func sub(t *testing.T, a, b assetcap.Amount) assetcap.Amount {
	t.Helper()
	v, err := a.Sub(b)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Balances cross the 64-bit word: a sender of 2^64+1 pays 2^64 plus a fee of
// 1 down to zero; a recipient near 2^128-1 receives one unit; a balance at
// 2^128-1 refuses one more; a full-width genesis allocation is accepted and
// the platform total may not exceed it.
func TestLargeBalances(t *testing.T) {
	ctx := context.Background()
	priv := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender := asset.AddressOf(priv.Public().(ed25519.PublicKey))
	rich := assetcap.Address{1}
	nearMax := sub(t, assetcap.MaxAmount, add(t, two64, assetcap.Units(1))) // genesis total = 2^128-1
	e := testEngine(t, "big", assetcap.Allocation{Address: sender, Amount: add(t, two64, assetcap.Units(1))}, assetcap.Allocation{Address: rich, Amount: nearMax})
	state, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := ReadAccount(ctx, modeltest.Reader(state), rich); a.Balance != nearMax {
		t.Fatalf("genesis %+v", a)
	}
	tx := signed(t, e, priv, Transaction{Kind: KindTransfer, Nonce: 1, Fee: assetcap.Units(1), Payload: &TransferPayload{To: rich, Amount: two64}})
	out, err := e.Execute(ctx, modeltest.Reader(state), []core.Transaction{tx})
	if err != nil {
		t.Fatal(err)
	}
	next, _ := core.ApplyStateChanges(ctx, state, out.Writes, out.Deletes)
	if a, _ := ReadAccount(ctx, modeltest.Reader(next), sender); !a.Balance.IsZero() || a.Nonce != 1 {
		t.Fatalf("sender %+v", a)
	}
	want := sub(t, assetcap.MaxAmount, assetcap.Units(1))
	if a, _ := ReadAccount(ctx, modeltest.Reader(next), rich); a.Balance != want {
		t.Fatalf("recipient %s, want %s", a.Balance, want)
	}
	if fees, _ := asset.Fees(out); fees != assetcap.Units(1) {
		t.Fatal("fee", fees)
	}
	// Re-executing the block from the same parent is byte-identical.
	again, err := e.Execute(ctx, modeltest.Reader(state), []core.Transaction{tx})
	if err != nil || !reflect.DeepEqual(again.Writes, out.Writes) {
		t.Fatal("replay differs", err)
	}
	// One more unit fits exactly; a further one overflows and is rejected.
	minted, err := e.Credit(ctx, modeltest.Reader(next), assetcap.Mint{ID: "one", To: rich, Amount: assetcap.Units(1)})
	if err != nil {
		t.Fatal(err)
	}
	next, _ = core.ApplyStateChanges(ctx, next, minted.Writes, minted.Deletes)
	if a, _ := ReadAccount(ctx, modeltest.Reader(next), rich); a.Balance != assetcap.MaxAmount {
		t.Fatal("not at 2^128-1", a.Balance)
	}
	if _, err := e.Credit(ctx, modeltest.Reader(next), assetcap.Mint{ID: "two", To: rich, Amount: assetcap.Units(1)}); !errors.Is(err, assetcap.ErrAmountOverflow) {
		t.Fatal("overflow accepted", err)
	}
	// A transfer into a full balance is rejected, not wrapped.
	state[key(rich)] = encodeAccount(assetcap.MaxAmount, 0)
	state[key(sender)] = encodeAccount(assetcap.Units(5), 0)
	tx = signed(t, e, priv, Transaction{Kind: KindTransfer, Nonce: 1, Fee: assetcap.Units(1), Payload: &TransferPayload{To: rich, Amount: assetcap.Units(1)}})
	if _, err := e.Execute(ctx, modeltest.Reader(state), []core.Transaction{tx}); !is(err, core.TransactionRejected) {
		t.Fatal("recipient overflow", err)
	}
	// Genesis totals beyond 2^128-1 are refused.
	if _, err := New(Config{Network: "x", Signatures: gcked.Verifier{}, Allocations: []assetcap.Allocation{{Address: sender, Amount: assetcap.MaxAmount}, {Address: rich, Amount: assetcap.Units(1)}}}); err == nil {
		t.Fatal("genesis supply above 2^128-1 accepted")
	}
	// Amount + Fee above 2^128-1 is malformed.
	if _, err := sign(e, priv, Transaction{Kind: KindTransfer, Nonce: 1, Fee: assetcap.Units(1), Payload: &TransferPayload{To: rich, Amount: assetcap.MaxAmount}}); err == nil {
		t.Fatal("cost overflow accepted")
	}
}

// Signed CBOR uses exactly 16 bytes for uint128. External JSON still uses canonical decimal strings.
func TestAmountCanonicalSigning(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	e := testEngine(t, "sig")
	tx := signed(t, e, key, Transaction{Kind: KindTransfer, Nonce: 1, Fee: assetcap.Units(1), Payload: &TransferPayload{To: assetcap.Address{3}, Amount: two64}})
	raw, _ := Unwrap(tx)
	payload, err := raw.SigningPayload()
	if err != nil || !bytes.Contains(payload, two64.Bytes()) || !bytes.Contains(payload, assetcap.Units(1).Bytes()) {
		t.Fatalf("payload %s %v", payload, err)
	}
	data, err := e.EncodeTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	if back, err := e.DecodeTransaction(data); err != nil || back.ID() != tx.ID() {
		t.Fatal("round trip", err)
	}
	for _, size := range []int{15, 17} {
		b := append([]byte{byte(0x40 + size)}, make([]byte, size)...)
		var a assetcap.Amount
		if wirecodec.Unmarshal(b, &a) == nil {
			t.Fatal("accepted invalid amount width")
		}
	}
	data, err = json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string][2]string{
		"number":       {`"Amount":"18446744073709551616"`, `"Amount":18446744073709551616`},
		"leading zero": {`"Amount":"18446744073709551616"`, `"Amount":"018446744073709551616"`},
		"fraction":     {`"Fee":"1"`, `"Fee":"1.0"`},
		"sign":         {`"Fee":"1"`, `"Fee":"+1"`},
		"over 2^128":   {`"Amount":"18446744073709551616"`, `"Amount":"340282366920938463463374607431768211456"`},
		"tampered":     {`"Amount":"18446744073709551616"`, `"Amount":"18446744073709551617"`},
	} {
		bad := bytes.Replace(data, []byte(edit[0]), []byte(edit[1]), 1)
		if bytes.Equal(bad, data) {
			t.Fatalf("%s: edit not applied", name)
		}
		var altered Transaction
		if err := json.Unmarshal(bad, &altered); err == nil && decode(e, altered) == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	// A signature does not carry over to a transaction with another amount.
	other := raw
	other.Payload.(*TransferPayload).Amount = add(t, two64, assetcap.Units(1))
	w, err := Wrap(other, e.Chain())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ValidateTransaction(context.Background(), w); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatal("signature isolation", err)
	}
}

// Records of the 64-bit format are corrupt for the 128-bit engine: an
// account (8+8 bytes), the shard supply (3×8), a stake (8) and an escrow
// (32+8). They are never reinterpreted.
func TestLegacyRecordsRejected(t *testing.T) {
	ctx := context.Background()
	a := assetcap.Address{4}
	legacy := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, 100), 1)
	if _, err := ReadAccount(ctx, modeltest.Reader{key(a): legacy}, a); err == nil {
		t.Fatal("legacy account record read")
	}
	if _, err := ReadSupply(ctx, modeltest.Reader{supplyKey: make([]byte, 24)}); err == nil {
		t.Fatal("legacy supply read")
	}
	if _, _, err := system.ReadStake(ctx, modeltest.Reader{"shard/gov/stake/" + string(a[:]): make([]byte, 8)}, a); err == nil {
		t.Fatal("legacy stake read")
	}
	e := testEngine(t, "escrow")
	rec := binary.BigEndian.AppendUint64(append([]byte(nil), a[:]...), 5)
	if _, err := e.Release(ctx, modeltest.Reader{escrowKey("x"): rec}, assetcap.Release{ID: "x", To: a}); err == nil {
		t.Fatal("legacy escrow released")
	}
	// Current records have the documented widths.
	if n := len(encodeAccount(assetcap.MaxAmount, 1)); n != 24 {
		t.Fatalf("account record %d bytes", n)
	}
}

// A cross-shard transfer of more than 2^64 units moves the same integer from
// source to destination, an empty destination block credits it, and both
// shards conserve: Σ balance + Burned + Out − In = genesis.
func TestCrossShardLargeAmountConserves(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	addr := assetcap.Address(Transaction{}.withKey(key).Sender())
	funds := add(t, big, big)
	src, env := neighborEngine(t, 2, 10, FeeTable{{CrossTransfer: assetcap.Units(3)}}, assetcap.Allocation{Address: addr, Amount: funds})
	dst, denv := neighborEngine(t, 1, 13, nil)
	x := signed(t, src, key, Transaction{Kind: KindCall, Nonce: 1, Fee: assetcap.Units(3), Payload: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: 1, To: addr, Amount: big})})
	out, err := src.ExecuteInContext(ctx, genesisOf(t, src), []core.Transaction{x}, env)
	if err != nil {
		t.Fatal(err)
	}
	envs, err := src.OutboundEnvelopes(out.Receipts)
	if err != nil || len(envs) != 1 {
		t.Fatal(envs, err)
	}
	_, input, _ := system.Receiver(envs[0])
	if p, _ := shardcap.DecodeTransfer(input); p.Amount != big {
		t.Fatalf("payload amount %s", p.Amount)
	}
	sstate := modeltest.Reader(out.Writes)
	sa, _ := ReadAccount(ctx, sstate, addr)
	ss, _ := ReadSupply(ctx, sstate)
	if ss.Out != big || ss.Burned != assetcap.Units(3) || add(t, add(t, sa.Balance, ss.Burned), ss.Out) != funds {
		t.Fatalf("source %+v %+v", sa, ss)
	}
	// An empty block of the destination credits the envelope.
	in, err := dst.ExecuteInContext(ctx, genesisOf(t, dst), nil, denv.with(envs[0]))
	if err != nil {
		t.Fatal(err)
	}
	dstate := modeltest.Reader(in.Writes)
	da, _ := ReadAccount(ctx, dstate, addr)
	ds, _ := ReadSupply(ctx, dstate)
	if da.Balance != big || ds.In != big || da.Nonce != 0 {
		t.Fatalf("destination %+v %+v", da, ds)
	}
	// Platform view: balances + burned + in flight (out − in) = genesis.
	total := add(t, add(t, add(t, sa.Balance, da.Balance), ss.Burned), sub(t, ss.Out, ds.In))
	if total != funds {
		t.Fatalf("platform total %s, genesis %s", total, funds)
	}
	// Restart: replaying both blocks from their parents is identical.
	again, err := dst.ExecuteInContext(ctx, genesisOf(t, dst), nil, denv.with(envs[0]))
	if err != nil || !reflect.DeepEqual(again.Writes, in.Writes) {
		t.Fatal("destination replay differs", err)
	}
	// Records written by the block round-trip through JSON of the receipt
	// layer unchanged.
	j, _ := json.Marshal(ds)
	if !bytes.Contains(j, []byte(`"In":"`+big.String()+`"`)) {
		t.Fatalf("supply JSON %s", j)
	}
}
