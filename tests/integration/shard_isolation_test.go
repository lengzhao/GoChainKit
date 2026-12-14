package integration

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/shard"
	store "github.com/lengzhao/GoChainKit/storage"
)

// noSources rejects every claim; this test sends none.
type noSources struct{}

func (noSources) VerifySource(context.Context, uint32, []byte) (shardcap.Source, error) {
	return shardcap.Source{}, errors.New("no claims in this test")
}

func shardKey(t *testing.T, mf *shard.Manifest, id uint32) ed25519.PrivateKey {
	t.Helper()
	for i := 0; i < 1<<16; i++ {
		seed := make([]byte, 32)
		binary.BigEndian.PutUint32(seed, uint32(i)+7000)
		k := ed25519.NewKeyFromSeed(seed)
		if mf.Home(asset.AddressOf(k[32:])) == id {
			return k
		}
	}
	t.Fatal("no key")
	return nil
}

func shardAddress(mf *shard.Manifest, id uint32) assetcap.Address {
	for i := uint64(1); ; i++ {
		var a assetcap.Address
		binary.BigEndian.PutUint64(a[:8], i)
		a[31] = 0xaa
		if mf.Home(a) == id {
			return a
		}
	}
}

// TestShardIsolationAndRouting covers T-ID-2, T-ID-3, T-WS-1 (HTTP) and
// T-WS-4: two shards of one platform run side by side, refuse each other's
// databases, envelopes, transactions and blocks, and keep producing when the
// other shard stops.
func TestShardIsolationAndRouting(t *testing.T) {
	ctx := context.Background()
	var now atomic.Int64
	now.Store(authorityGenesis)
	clock := func() time.Time { return time.Unix(now.Load(), 0) }
	memberKeys := [2][]ed25519.PrivateKey{}
	mf := &shard.Manifest{Version: shard.Version, Name: "isolation", ShardCount: 2, GenesisTime: authorityGenesis, SlotSeconds: 1}
	for s := range uint32(2) {
		k := make([]byte, 32)
		k[0], k[1] = 0x5a, byte(s+1)
		key := ed25519.NewKeyFromSeed(k)
		memberKeys[s] = []ed25519.PrivateKey{key}
		mf.Shards = append(mf.Shards, shard.Shard{ID: s, Members: []shard.Member{{ID: fmt.Sprintf("s%d-v00", s), Key: shard.Key{Algorithm: shard.KeyAlgorithm, Bytes: shard.Bytes(key[32:])}}}})
	}
	senders := [2]ed25519.PrivateKey{shardKey(t, mf, 0), shardKey(t, mf, 1)}
	for s := range uint32(2) {
		mf.Shards[s].Allocations = []shard.Allocation{{Address: shard.HexAddress(asset.AddressOf(senders[s][32:])), Amount: 1000}}
	}
	mf.Normalize()
	if e := mf.Validate(); e != nil {
		t.Fatal(e)
	}
	engine := func(s uint32) *account.Engine {
		pid := mf.PlatformID()
		m, e := account.New(account.Config{Network: mf.Network(s), Signatures: suite.Verifier{}, Shard: &account.ShardConfig{Platform: pid[:], ID: s, Count: mf.ShardCount}, Verifier: noSources{}, Allocations: mf.Shards[s].AssetAllocations()})
		if e != nil {
			t.Fatal(e)
		}
		return m
	}
	dir := t.TempDir()
	nodes := [2]*authorityNode{}
	for s := range uint32(2) {
		nodes[s] = startPoANode(t, filepath.Join(dir, fmt.Sprint(s)), 0, clock, memberKeys[s], engine(s))
	}
	chain := func(s int) core.ID { return nodes[s].protocol.ExecutionModel().(*account.Engine).Chain() }
	if chain(0) == chain(1) || nodes[0].protocol.Protocol() == nodes[1].protocol.Protocol() {
		t.Fatal("shards share a chain identity")
	}

	// T-ID-3: connecting the shards imports nothing across them.
	_ = nodes[0].network.Connect(ctx, nodes[1].network.Addresses()[0])
	head := func(s int) (core.ID, uint64) {
		id, e := nodes[s].ledger.Head(ctx)
		if e != nil {
			t.Fatal(e)
		}
		b, e := nodes[s].ledger.Block(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		h, _ := nodes[s].protocol.BlockHeight(b)
		return id, h
	}
	for slot := int64(1); slot <= 3; slot++ {
		now.Store(authorityGenesis + slot)
		authorityWait(t, nodes[:], func() bool {
			_, h0 := head(0)
			_, h1 := head(1)
			return h0 == uint64(slot) && h1 == uint64(slot)
		})
	}
	for s := range 2 {
		id, _ := head(s)
		for h := id; ; {
			b, e := nodes[s].ledger.Block(ctx, h)
			if e != nil {
				t.Fatal(e)
			}
			env, e := composed.Unwrap(b)
			if e != nil {
				t.Fatal(e)
			}
			if string(env.Header.Binding) != string(chain(s)) {
				t.Fatalf("shard %d stored a block of another chain", s)
			}
			if env.Header.Height == 0 {
				break
			}
			h = core.ID(string(env.Header.Parent))
		}
	}

	// T-WS-1 over HTTP: misdirected submissions and queries answer 421.
	api := func(s int) string { return nodes[s].api.Addresses()[0] }
	signed := func(s uint32, nonce uint64) (account.Transaction, core.Transaction) {
		raw := account.Transaction{Kind: account.KindTransfer, Shard: s, Nonce: nonce, To: shardAddress(mf, s), Amount: 5}
		if e := raw.Sign(ctx, suite.Key(senders[s]), chain(int(s))); e != nil {
			t.Fatal(e)
		}
		tx, e := account.Wrap(raw, chain(int(s)))
		if e != nil {
			t.Fatal(e)
		}
		return raw, tx
	}
	_, tx1 := signed(1, 1)
	wire1, e := nodes[1].protocol.EncodeTransaction(tx1)
	if e != nil {
		t.Fatal(e)
	}
	body := map[string]any{"data": base64.StdEncoding.EncodeToString(wire1)}
	reply := apiCall(t, api(0)+"/v1/transactions", "POST", body, 421)
	if errBody := reply["error"].(map[string]any); errBody["code"] != "wrong_shard" || errBody["expected"] != float64(1) {
		t.Fatal(reply)
	}
	addr1 := asset.AddressOf(senders[1][32:])
	if r := apiCall(t, api(0)+"/v1/accounts/"+hex.EncodeToString(addr1[:]), "GET", nil, 421); r["error"].(map[string]any)["expected"] != float64(1) {
		t.Fatal(r)
	}
	if r := apiCall(t, api(1)+"/v1/accounts/"+hex.EncodeToString(addr1[:]), "GET", nil, 200); r["balance"] != "1000" {
		t.Fatal(r)
	}
	apiCall(t, api(1)+"/v1/transactions", "POST", body, 202)

	// T-WS-4: another shard's transaction cannot enter a shard-0 block: the
	// draft is refused, and an importer decoding a forged body (block bodies
	// decode each transaction through the model) gets the same error.
	id0, _ := head(0)
	parent, _ := nodes[0].ledger.Block(ctx, id0)
	var wrong *account.WrongShardError
	if _, e = nodes[0].protocol.Draft(ctx, parent, []core.Transaction{tx1}); !errors.As(e, &wrong) || wrong.Expected != 1 {
		t.Fatal("misdirected transaction drafted", e)
	}
	if _, e = nodes[0].protocol.DecodeTransaction(wire1); !errors.As(e, &wrong) || wrong.Expected != 1 {
		t.Fatal("misdirected transaction decoded", e)
	}

	// T-ID-2: a shard cannot open the other shard's database.
	nodes[1].stop(t)
	other, e := store.NewKV(store.KVConfig{}, store.KVDeps{Backend: testbackend.Bolt(t, filepath.Join(dir, "1", "chain.db")), Protocol: nodes[0].protocol})
	if e == nil {
		if e = other.Start(ctx); e == nil {
			other.Stop(ctx)
			t.Fatal("shard 0 opened shard 1's database")
		}
	}

	// Shard 0 keeps producing and accepting its own transfers with shard 1 down.
	_, tx0 := signed(0, 1)
	wire0, _ := nodes[0].protocol.EncodeTransaction(tx0)
	apiCall(t, api(0)+"/v1/transactions", "POST", map[string]any{"data": base64.StdEncoding.EncodeToString(wire0)}, 202)
	now.Store(authorityGenesis + 4)
	authorityWait(t, nodes[:1], func() bool {
		_, e := nodes[0].ledger.Confirmation(ctx, tx0.ID())
		return e == nil
	})
	addr0 := asset.AddressOf(senders[0][32:])
	if r := apiCall(t, api(0)+"/v1/accounts/"+hex.EncodeToString(addr0[:]), "GET", nil, 200); r["balance"] != "995" || r["nonce"] != "1" {
		t.Fatal(r)
	}
}
