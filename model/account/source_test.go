package account_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/storage/journal"
)

func sourceRules() *account.SourceConfig {
	return &account.SourceConfig{Compiler: sha256.Sum256([]byte("compiler-test")), Runtime: sha256.Sum256([]byte("runtime-test")), BaseGas: 100, ByteGas: 2, StoreByteGas: 1, CompileGas: 500, MaxSourceBytes: 256, BlockCount: 1, BlockBytes: 256, PendingCount: 2, PendingBytes: 512, Work: 1, ABIBytes: 256, DueWork: 2, DueABIBytes: 512}
}

const sample = "package main\n//vm:view\nfunc Read() uint64 { return 1 }\n"

func publication(t *testing.T, src string, gas uint64) account.Transaction {
	s := sourceRules()
	call, err := account.PublishCall([]byte(src), s.Compiler, s.Runtime, gas)
	if err != nil {
		t.Fatal(err)
	}
	return account.Transaction{Shard: account.ShardID(1), Nonce: 1, MaxFee: asset.Units(20000), Call: call}
}
func TestPublishVector(t *testing.T) {
	tx := publication(t, sample, 10000)
	if tx.IsDeploy() || !tx.IsPublish() {
		t.Fatal("route")
	}
	if err := tx.Sign(context.Background(), gcked.Key(ed25519.NewKeyFromSeed(make([]byte, 32))), "test-genesis"); err != nil {
		t.Fatal(err)
	}
	raw, err := wirecodec.Marshal(tx)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/publish.hex")
	if err != nil || hex.EncodeToString(raw) != string(bytes.TrimSpace(want)) {
		t.Fatal("signature vector", err)
	}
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
	cfg := account.Config{Network: account.ShardNetwork(xPlatform[:], 1), Shard: &account.ShardConfig{Platform: xPlatform[:], ID: 1}, Signatures: gcked.Verifier{}, Contracts: &account.ContractConfig{Runtime: rt, Journals: j, Source: sourceRules(), Resolver: new(outcome)}}
	engine, err := account.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = engine.BindChain("test-genesis"); err != nil {
		t.Fatal(err)
	}
	verified, err := engine.DecodeTransaction(raw)
	if err != nil {
		t.Fatal(err)
	}
	round, err := engine.EncodeTransaction(verified)
	if err != nil || !bytes.Equal(round, raw) {
		t.Fatal("engine round trip", err)
	}
	cfg.Contracts.Source = nil
	disabled, err := account.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = disabled.BindChain("test-genesis"); err != nil {
		t.Fatal(err)
	}
	if _, err = disabled.DecodeTransaction(raw); err == nil {
		t.Fatal("disabled publish")
	}
	var decoded account.Transaction
	if err := wirecodec.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	p, err := account.DecodePublish(decoded.Args)
	if err != nil || account.ContractID(p.Address()) != "contract_fc1eb313ee4ea3ed4af3c81c9ea443e12a04b5ecff4bca9b8c792d0321590dbb" {
		t.Fatal("address", err)
	}
	for _, mutate := range []func(*account.Transaction){
		func(x *account.Transaction) { x.Shard = nil }, func(x *account.Transaction) { x.Shard = account.ShardID(0) }, func(x *account.Transaction) { x.Allowance = asset.Units(1) }, func(x *account.Transaction) { x.Args = append(x.Args, 0) }, func(x *account.Transaction) { x.Method = "Unknown" },
	} {
		x := tx
		mutate(&x)
		if _, err := x.SigningPayload(); err == nil {
			t.Fatal("accepted invalid shape")
		}
	}
}

type outcome struct{ value account.SourceResult }

func (o *outcome) Resolve(context.Context, core.ID, uint64, account.SourceRecord) (account.SourceResult, error) {
	return o.value, nil
}
func TestPublishBlock(t *testing.T) {
	o := new(outcome)
	c := newSourceShard(t, 2, account.GasSchedule{GasPrice: asset.Units(2)}, sourceRules(), o)
	tx := publication(t, sample, 10000)
	p, _ := account.DecodePublish(tx.Args)
	key := account.SourceKey(p.Address())
	signed := c.sign(tx)
	raw, err := c.engine.EncodeTransaction(signed)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := c.engine.DecodeTransaction(raw)
	if err != nil || decoded.ID() != signed.ID() {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if _, err = c.engine.DecodeTransaction(raw); err == nil {
		t.Fatal("signature")
	}
	next := c.sign(publication(t, sample+" ", 10000))
	var rejected *core.TransactionError
	if _, err = c.try(nil, decoded, next); !errors.As(err, &rejected) || rejected.Disposition != core.TransactionDeferred {
		t.Fatal("quota", err)
	}
	c.slot--
	c.nonce--
	out, rs := c.run(nil, decoded)
	if fee(t, out) != 1530 || rs[0].Contract != string(account.ContractID(p.Address())) || rs[0].Status != account.StatusSuccess {
		t.Fatal(rs[0])
	}
	rec, err := account.DecodeSource(c.state[key])
	if err != nil || rec.Window != 30 || rec.Height != 11 || rec.Due != 41 || rec.Result.Status != account.Pending {
		t.Fatal(rec, err)
	}
	out, rs = c.run(nil, c.sign(tx), c.sign(publication(t, sample+" ", 1)))
	if fee(t, out) != 202 || rs[0].Status != account.StatusRevert || rs[1].Status != account.StatusOutOfGas {
		t.Fatal(rs)
	}
	c.slot = 39
	c.run(nil)
	if _, err := c.try(nil); err == nil {
		t.Fatal("missing result extended deadline")
	}
	c.slot--
	o.value = account.SourceResult{Status: account.Rejected, Code: 1}
	c.run(nil)
	rec, err = account.DecodeSource(c.state[key])
	if err != nil || rec.Result.Status != account.Rejected || c.state[account.DueKey(41, signed.ID())] != nil {
		t.Fatal(rec, err)
	}
}

func TestPublishWindowAndIdentity(t *testing.T) {
	s := sourceRules()
	d := uint64(60)
	hash := sha256.Sum256([]byte("linked"))
	o := &outcome{account.SourceResult{Status: account.Active, ABI: []byte("abi"), LinkedHash: hash, ManifestHash: hash, GasProfileHash: hash}}
	shard := func() *shardChain { return newSourceShard(t, 2, account.GasSchedule{}, s, o) }
	base := shard().engine.Protocol()
	s.Window = &d
	c := shard()
	if c.engine.Protocol() == base {
		t.Fatal("window not bound")
	}
	d = 30
	if shard().engine.Protocol() != base {
		t.Fatal("default identity")
	}
	s.DueWork++
	if shard().engine.Protocol() == base {
		t.Fatal("quota not bound")
	}
	s.DueWork--
	s.ByteGas++
	if shard().engine.Protocol() == base {
		t.Fatal("gas not bound")
	}
	tx := publication(t, sample, 10000)
	p, _ := account.DecodePublish(tx.Args)
	key := account.SourceKey(p.Address())
	out, receipts := c.run(nil, c.sign(tx))
	paid := fee(t, out)
	if paid > u64(tx.MaxFee) || paid != u64(receipts[0].Fee) {
		t.Fatal(receipts)
	}
	checkPayer := func() {
		payer, err := account.ReadAccount(t.Context(), core.NewMapState(c.state, ""), sha256.Sum256(c.key.Public().(ed25519.PublicKey)))
		if err != nil || payer.Nonce != 1 || u64(payer.Balance) != funds-paid {
			t.Fatal(payer, err)
		}
	}
	checkPayer()
	c.slot = 69
	c.run(nil)
	rec, err := account.DecodeSource(c.state[key])
	if err != nil || rec.Result.Status != account.Pending || rec.Due != 71 {
		t.Fatal(rec, err)
	}
	c.run(nil)
	rec, err = account.DecodeSource(c.state[key])
	if err != nil || rec.Result.Status != account.Active || !bytes.Equal(rec.Result.ABI, o.value.ABI) {
		t.Fatal(rec, err)
	}
	checkPayer()
	raw := bytes.Clone(c.state[key])
	raw[len(raw)-69] ^= 1
	if _, err := account.DecodeSource(raw); err == nil {
		t.Fatal("accepted corrupted ABI digest")
	}
}

func TestPublishQuota(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*account.SourceConfig)
	}{
		{"due work", func(s *account.SourceConfig) { s.DueWork = 1 }},
		{"due ABI", func(s *account.SourceConfig) { s.DueABIBytes = 256 }},
		{"pending count", func(s *account.SourceConfig) { s.PendingCount = 1 }},
		{"pending bytes", func(s *account.SourceConfig) { s.PendingBytes = 256 }},
		{"block bytes", func(s *account.SourceConfig) { s.BlockBytes = 256 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sourceRules()
			s.BlockCount = 2
			s.BlockBytes = 512
			tc.configure(s)
			c := newSourceShard(t, 2, account.GasSchedule{}, s, new(outcome))
			src := sample + string(bytes.Repeat([]byte(" "), 100))
			a, b := c.sign(publication(t, src, 10000)), c.sign(publication(t, src+" ", 10000))
			var reject *core.TransactionError
			if _, err := c.try(nil, a, b); !errors.As(err, &reject) || reject.Disposition != core.TransactionDeferred {
				t.Fatal(err)
			}
			c.slot--
			c.run(nil, a)
			if s.PendingCount == 1 || s.PendingBytes == 256 {
				if _, err := c.try(nil, b); !errors.As(err, &reject) || reject.Disposition != core.TransactionDeferred {
					t.Fatal("pending quota", err)
				}
			} else {
				c.run(nil, b)
			}
		})
	}
}
