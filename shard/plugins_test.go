package shard_test

import (
	"bytes"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/batchbft"
	_ "github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/shard"
	_ "github.com/lengzhao/GoChainKit/shard/accountbatchbft"
	"github.com/lengzhao/GoChainKit/shard/accountpoa"
	_ "github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/pluginkit"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func init() {
	pluginkit.Register("shard/profile/test-custom", func() (*shard.Profile, error) {
		p := accountpoa.NewProfile()
		p.Plugins.Selector = "test/selector"
		p.Plugins.Hub = "test/hub"
		base := p.Policy
		p.Policy = func(m *shard.Manifest) shard.NodePolicy {
			policy := base(m)
			policy.PerSender = 19
			return policy
		}
		return p, nil
	})
}

var profileBuilds, verifierBuilds atomic.Int64

func init() {
	pluginkit.Register("shard/profile/test-reuse", func() (*shard.Profile, error) {
		profileBuilds.Add(1)
		p := accountpoa.NewProfile()
		p.Plugins.Verifier = "test/profile-verifier"
		return p, nil
	})
	pluginkit.Register("test/profile-verifier", func() (*suite.Verifier, error) {
		verifierBuilds.Add(1)
		return &suite.Verifier{}, nil
	})
}

func TestProfileReuseAndVerifier(t *testing.T) {
	m := shard.Manifest{Version: shard.Version, Name: "reuse", Profile: "test-reuse", GenesisTime: 1700000000,
		Management: shard.Management{PublicitySlots: 24},
		Shards:     []shard.Shard{{ID: 1, Members: []shard.Member{{ID: "alice", Key: shard.Key{Algorithm: shard.KeyAlgorithm, Bytes: bytes.Repeat([]byte{1}, 32)}}}}}}
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	cfg := shard.TopologyConfig{Manifest: string(raw), File: filepath.Join(t.TempDir(), "state")}
	before, verifiers := profileBuilds.Load(), verifierBuilds.Load()
	topo, err := shard.NewTopology(cfg, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	regs := []shardcap.Registration{{ID: 2, Parent: 1, Activation: 90, Slot: 4, ParentBlock: bytes.Repeat([]byte{3}, 32)}}
	if _, err = topo.Advance(t.Context(), regs, 80); err != nil {
		t.Fatal(err)
	}
	if n := profileBuilds.Load() - before; n != 1 {
		t.Fatalf("profile constructed %d times in one topology", n)
	}
	if n := verifierBuilds.Load() - verifiers; n != 3 {
		t.Fatalf("expected selected verifier for original and both rebuilt genesis blocks, got %d", n)
	}
	if _, err = shard.NewTopology(cfg, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if n := profileBuilds.Load() - before; n != 2 {
		t.Fatalf("reopened topology must resolve one independent profile, total %d", n)
	}
}
