package accountwallet_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	q "github.com/lengzhao/GoChainKit/cap/query/account"
	abi "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/storage/journal"

	terminal "github.com/lengzhao/GoChainKit/examples/terminal"
	w "github.com/lengzhao/GoChainKit/wallet/account"
	gckks "github.com/lengzhao/GoChainKit/wallet/account/keystore"
	gckpass "github.com/lengzhao/GoChainKit/wallet/account/passkey"
	walletkit "github.com/lengzhao/WalletKit"
)

func TestSourceCLI(t *testing.T) {
	ctx := t.Context()
	n, a, s := setup(t)
	wallet, err := w.New(ctx, s.S)
	if err != nil {
		t.Fatal(err)
	}
	platform := &q.Platform{Platform: n.p.Platform, ShardCount: 2}
	for _, sh := range n.p.Shards {
		platform.Shards = append(platform.Shards, q.PlatformShard(sh))
	}
	check := func(snapshot *w.Contract, tx w.Tx, call account.Call) {
		t.Helper()
		want, e := wallet.QuoteAndSign(ctx, platform, 1, account.Transaction{Nonce: tx.Nonce, Call: call}, nil, nil)
		if e != nil {
			t.Fatal(e)
		}
		ad := w.Adapter{P: n.p}
		if _, err := w.Sign(ctx, n.p, a, tx, s); !errors.Is(err, walletkit.ErrUnauthorized) {
			t.Fatal("generic sign", err)
		}
		if _, err := gckpass.PaymentIntent(ad, a, tx, gckpass.Display{}); err == nil {
			t.Fatal("SPC")
		}
		if _, err := gckks.SignContract(ctx, ad, a, &tx, snapshot, s, terminal.TerminalPrompt(strings.NewReader("cancel"), &bytes.Buffer{})); !errors.Is(err, walletkit.ErrRejected) {
			t.Fatal("cancel", err)
		}
		for i, edit := range []func(*w.Tx){
			func(x *w.Tx) { x.Nonce++ },
			func(x *w.Tx) { x.Fee++ },
			func(x *w.Tx) { x.GasLimit++ },
			func(x *w.Tx) { x.Allowance = asset.Units(7) },
			func(x *w.Tx) { x.Args[len(x.Args)-1] ^= 1 },
			func(x *w.Tx) { x.Method += "X" },
			func(x *w.Tx) { x.To[0] ^= 1 },
			func(x *w.Tx) { x.Shard = account.ShardID(2) },
			func(x *w.Tx) { x.PublicKey = []byte{1} },
		} {
			x := tx
			x.Args = bytes.Clone(tx.Args)
			if got, err := gckks.SignContract(ctx, ad, a, &x, snapshot, s, func(context.Context, string) error { edit(&x); return nil }); !errors.Is(err, walletkit.ErrUnauthorized) || got.Data != "" {
				t.Fatal(i, err)
			}
		}
		got, e := gckks.SignContract(ctx, ad, a, &tx, snapshot, s, func(_ context.Context, review string) error {
			for _, field := range []string{"Domain", "account/tx", a.Address, "MaxFee", "GasLimit", "Allowance", "Source SHA256", tx.Method} {
				if !strings.Contains(review, field) {
					t.Fatal(review)
				}
			}
			if snapshot != nil && !strings.Contains(review, "18446744073709551615") {
				t.Fatal(review)
			}
			t.Log(review)
			return nil
		})
		if e != nil || got.Data != want.Data || got.ID != want.ID {
			t.Fatal("CLI signature mismatch", e)
		}
		if _, e = n.admit(1, rawData(t, got)); e != nil {
			t.Fatal(e)
		}
		decoded, e := got.Decode()
		if e != nil || !bytes.Equal(decoded.Args, call.Args) {
			t.Fatal(e)
		}
		t.Log(tx.Method, "CLI canonical bytes and node admission", got.ID)
	}
	src := []byte("package contract\n//vm:view\nfunc Read() uint64{return 1}")
	cfg := account.SourceConfig{Compiler: [32]byte{1}, Runtime: [32]byte{2}, BaseGas: 100, ByteGas: 2, StoreByteGas: 1, CompileGas: 500, MaxSourceBytes: 256}
	cfg.BlockCount, cfg.PendingCount, cfg.BlockBytes, cfg.PendingBytes = 1, 1, 256, 256
	cfg.Work, cfg.DueWork, cfg.ABIBytes, cfg.DueABIBytes = 1, 1, 8192, 8192
	rt, e := contract.Open(ctx, contract.Config{CacheDir: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	defer rt.Stop(ctx)
	j, e := journal.New(journal.Config{})
	if e != nil {
		t.Fatal(e)
	}
	id := sha256.Sum256([]byte("walletkit-test-platform"))
	engine, e := account.New(account.Config{Network: n.p.Shards[0].Network, Signatures: suite.Verifier{}, Shard: &account.ShardConfig{Platform: id[:], ID: 1}, Contracts: &account.ContractConfig{Source: &cfg, Runtime: rt, Journals: j, Resolver: admissionOnly{}}})
	if e != nil {
		t.Fatal(e)
	}
	if e = engine.BindChain(platform.ChainID(1)); e != nil {
		t.Fatal(e)
	}
	n.engines[1] = engine
	addr, e := w.Preview(src, cfg)
	if e != nil {
		t.Fatal(e)
	}
	pub, e := n.p.BuildPublish(1, 1, src, cfg)
	gas := 600 + 3*uint64(len(src))
	if e != nil || pub.Fee != 2*gas {
		t.Fatal(pub, e)
	}
	c, e := account.PublishCall(src, cfg.Compiler, cfg.Runtime, gas)
	if e != nil {
		t.Fatal(e)
	}
	decoded, e := account.DecodePublish(c.Args)
	if e != nil || decoded.Address() != addr {
		t.Fatal(e)
	}
	check(nil, pub, c)
	type Item struct {
		Amount uint64
		Data   []byte
	}
	type Batch struct {
		Items []Item
		Delta int64
	}
	v := Batch{[]Item{{math.MaxUint64, []byte{1, 2}}}, math.MinInt64}
	args, e := abi.EncodeArgs(v)
	if e != nil {
		t.Fatal(e)
	}
	raw, e := abi.DecodeArgs(args)
	if e != nil {
		t.Fatal(e)
	}
	p := abi.Parameter{Schema: raw.Args[0].Type}
	f := abi.Function{Name: "Write", Inputs: []abi.Parameter{p}, Outputs: []abi.Parameter{p, {Type: "error"}}}
	data, _ := json.Marshal(map[string]any{"version": 3, "functions": []abi.Function{f}})
	snap := w.Contract{At: "ab", Shard: 1, ABI: data, Meta: q.Source{Address: fmt.Sprintf("%x", addr[:]), ABIHash: fmt.Sprintf("%x", sha256.Sum256(data)), Status: "Active"}}
	snap.Source = src
	snap.Meta.SourceHash = fmt.Sprintf("%x", sha256.Sum256(src))
	snap.Meta.Compiler = fmt.Sprintf("%x", cfg.Compiler)
	snap.Meta.Runtime = fmt.Sprintf("%x", cfg.Runtime)
	input := json.RawMessage(`{"Items":[{"Amount":"18446744073709551615","Data":"AQI="}],"Delta":"-9223372036854775808"}`)
	tx, e := n.p.BuildCall(snap, 2, 100000, "Write", input)
	if e != nil || !bytes.Equal(tx.Args, args) {
		t.Fatal(e)
	}
	check(&snap, tx, account.Call{Contract: addr, Method: "Write", Args: args, GasLimit: 100000})
	limit, err := asset.ParseAmount("18446744073709551616")
	if err != nil {
		t.Fatal(err)
	}
	tx.Allowance = limit
	ad := w.Adapter{P: n.p}
	if _, err := gckks.SignContract(ctx, ad, a, &tx, &snap, gckks.Signer{S: keystoreSigner(t)}, func(context.Context, string) error { t.Fatal("wrong key prompted"); return nil }); !errors.Is(err, walletkit.ErrUnauthorized) {
		t.Fatal(err)
	}
	signed, err := gckks.SignContract(ctx, ad, a, &tx, &snap, s, func(_ context.Context, review string) error {
		if !strings.Contains(review, "Allowance 18446744073709551616") {
			t.Fatal(review)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := signed.Decode()
	if err != nil || result.Allowance != limit {
		t.Fatal(result, err)
	}
	t.Log("Write allowance round trip", limit.String())
	fn, e := snap.Function("Write")
	if e != nil {
		t.Fatal(e)
	}
	value, e := fn.Decode(raw.Args[0].Data)
	if e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(value)
	again, e := fn.Encode([]json.RawMessage{b})
	if e != nil || !bytes.Equal(again, args) {
		t.Fatal(string(b), e)
	}
	for _, bad := range []string{`{"Items":[],"Delta":"-9223372036854775809"}`, `{"Items":[],"Delta":"9223372036854775808"}`, `{"Items":[{"Amount":"18446744073709551616","Data":""}],"Delta":0}`} {
		if _, e = n.p.BuildCall(snap, 2, 1, "Write", json.RawMessage(bad)); e == nil {
			t.Fatal(bad)
		}
	}
	if _, e = n.p.BuildCall(snap, 2, math.MaxUint64, "Write", input); e == nil {
		t.Fatal("fee overflow")
	}
	snap.ABI[0] ^= 1
	if _, e = snap.Function("Write"); e == nil {
		t.Fatal("ABI mismatch")
	}
}

type admissionOnly struct{}

func (admissionOnly) Resolve(context.Context, core.ID, uint64, account.SourceRecord) (account.SourceResult, error) {
	panic("unexpected compilation during transaction decode")
}
