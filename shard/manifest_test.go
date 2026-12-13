package shard

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
)

// sample builds a valid platform of shards × n members.
func sample(shards uint32, n int) *Manifest {
	m := &Manifest{Version: 1, Name: "test", ShardCount: shards, GenesisTime: 1700000000}
	for s := range shards {
		sh := Shard{ID: s}
		for i := range n {
			key := bytes.Repeat([]byte{byte(s*100) + byte(i) + 1}, 32)
			sh.Members = append(sh.Members, Member{ID: fmt.Sprintf("s%d-v%02d", s, i), Key: Key{KeyAlgorithm, key}})
		}
		sh.Allocations = []Allocation{{Address: homeAddress(shards, s), Amount: 1000}}
		m.Shards = append(m.Shards, sh)
	}
	m.Normalize()
	return m
}

func homeAddress(shards, s uint32) HexAddress {
	var a HexAddress
	binary.BigEndian.PutUint64(a[:8], uint64(s)+uint64(shards)*7)
	a[31] = byte(s)
	return a
}

func TestParseRoundTripAndDefaults(t *testing.T) {
	m := sample(2, 21)
	if m.SlotSeconds != 2 || m.EpochSlots != 100 || m.Quorum != 15 || m.Limits.MaxBlockTransactions != 4000 || m.StateCommitment != "state-tree/v1" {
		t.Fatalf("defaults: %+v", m)
	}
	if e := m.Validate(); e != nil {
		t.Fatal(e)
	}
	data, e := m.Marshal()
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(string(data), "bytes: "+"AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=") {
		t.Fatalf("member keys are not base64:\n%s", data)
	}
	back, e := Parse(data)
	if e != nil {
		t.Fatal(e)
	}
	if back.PlatformID() != m.PlatformID() {
		t.Fatal("round trip changed the platform ID")
	}
	// Omitted defaults derive the same platform as written-out defaults.
	sparse := strings.NewReplacer("slotSeconds: 2\n", "", "epochSlots: 100\n", "", "quorum: 15\n", "").Replace(string(data))
	if sparse == string(data) {
		t.Fatal("test did not drop defaults")
	}
	if back, e = Parse([]byte(sparse)); e != nil || back.PlatformID() != m.PlatformID() {
		t.Fatal("defaults changed the platform ID", e)
	}
	if _, e = Parse(append(data, []byte("unknown: 1\n")...)); e == nil {
		t.Fatal("accepted an unknown field")
	}
	if _, e = Parse(append(data, []byte("---\nversion: 1\n")...)); e == nil {
		t.Fatal("accepted a second document")
	}
}

func TestPlatformIdentity(t *testing.T) {
	base := sample(2, 4)
	id := base.PlatformID()
	if id != sample(2, 4).PlatformID() {
		t.Fatal("platform ID not deterministic")
	}
	for name, change := range map[string]func(*Manifest){
		"name":     func(m *Manifest) { m.Name = "other" },
		"genesis":  func(m *Manifest) { m.GenesisTime++ },
		"slot":     func(m *Manifest) { m.SlotSeconds = 3 },
		"member":   func(m *Manifest) { m.Shards[1].Members[3].Key.Bytes = bytes.Repeat([]byte{99}, 32) },
		"order":    func(m *Manifest) { s := m.Shards[0].Members; s[0], s[1] = s[1], s[0] },
		"balance":  func(m *Manifest) { m.Shards[0].Allocations[0].Amount++ },
		"limits":   func(m *Manifest) { m.Limits.MaxBlockTransactions = 1 },
		"contract": func(m *Manifest) { m.Contracts.Runtime = "wasi" },
	} {
		m := sample(2, 4)
		change(m)
		if m.PlatformID() == id {
			t.Errorf("%s did not change the platform ID", name)
		}
	}
	net0, net1 := base.Network(0), base.Network(1)
	if net0 == net1 || !strings.HasPrefix(net0, "gck-shard/") || !strings.HasSuffix(net1, "/1") || len(net0) != len("gck-shard/")+64+2 {
		t.Fatalf("networks %q %q", net0, net1)
	}
}

func TestValidateRejects(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*Manifest)
		want   string
	}{
		"version":       {func(m *Manifest) { m.Version = 2 }, "version"},
		"shard count":   {func(m *Manifest) { m.ShardCount = 3 }, "shardCount"},
		"shard order":   {func(m *Manifest) { m.Shards[0].ID, m.Shards[1].ID = 1, 0 }, "ordered"},
		"member count":  {func(m *Manifest) { m.Shards[1].Members = m.Shards[1].Members[:3] }, "members"},
		"duplicate id":  {func(m *Manifest) { m.Shards[1].Members[0].ID = "s0-v00" }, "duplicated"},
		"shared key":    {func(m *Manifest) { m.Shards[1].Members[0].Key = m.Shards[0].Members[0].Key }, "unique"},
		"key size":      {func(m *Manifest) { m.Shards[0].Members[0].Key.Bytes = []byte{1} }, "32-byte"},
		"algorithm":     {func(m *Manifest) { m.Shards[0].Members[0].Key.Algorithm = "rsa" }, "32-byte"},
		"quorum":        {func(m *Manifest) { m.Quorum = 2 }, "quorum"},
		"foreign alloc": {func(m *Manifest) { m.Shards[0].Allocations[0].Address = homeAddress(2, 1) }, "belongs to shard 1"},
		"zero alloc":    {func(m *Manifest) { m.Shards[0].Allocations[0].Amount = 0 }, "zero"},
		"supply": {func(m *Manifest) {
			m.Shards[0].Allocations[0].Amount = 1 << 62
			m.Shards[1].Allocations[0].Amount = 1<<62 + 1
		}, "2^63"},
		"slot": {func(m *Manifest) { m.SlotSeconds = -1 }, "slotSeconds"},
	} {
		m := sample(2, 4)
		c.change(m)
		if e := m.Validate(); e == nil || !strings.Contains(e.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, e, c.want)
		}
	}
}

func TestHomeRotationAndSlots(t *testing.T) {
	m := sample(3, 21)
	counts := map[uint32]int{}
	for i := range 3000 {
		var a assetcap.Address
		binary.BigEndian.PutUint64(a[:8], uint64(i)*0x9e3779b97f4a7c15)
		counts[m.Home(a)]++
	}
	for s := range uint32(3) {
		if counts[s] < 900 {
			t.Fatalf("home() unbalanced: %v", counts)
		}
	}
	sh, _ := m.Shard(1)
	if sh.Expected(1).ID != "s1-v00" || sh.Expected(21).ID != "s1-v20" || sh.Expected(22).ID != "s1-v00" {
		t.Fatal("rotation must be members[(slot-1) % n]")
	}
	if v := sh.Validators(); len(v) != 21 || string(v[5].ID) != "s1-v05" || !bytes.Equal(v[5].Key.Bytes, sh.Members[5].Key.Bytes) {
		t.Fatal("validators")
	}
	if slot, start := m.Slot(m.GenesisTime + 5); slot != 2 || start != m.GenesisTime+4 {
		t.Fatal("slot", slot, start)
	}
	if _, e := m.Shard(3); e == nil {
		t.Fatal("accepted a missing shard")
	}
	if _, e := sh.Member("s0-v00"); e == nil {
		t.Fatal("found a member of another shard")
	}
}
