package shard

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// sample builds a valid platform of shards × n members.
func sample(shards uint64, n int) *Manifest {
	m := &Manifest{Version: Version, Name: "test", GenesisTime: 1700000000}
	for s := range shards {
		sh := Shard{ID: s + 1}
		for i := range n {
			key := bytes.Repeat([]byte{byte(s*100) + byte(i) + 1}, 32)
			sh.Members = append(sh.Members, Member{ID: fmt.Sprintf("s%d-v%02d", s, i), Key: Key{KeyAlgorithm, key}})
		}
		sh.Allocations = []Allocation{{Address: homeAddress(shards, s), Amount: assetcap.Units(1000)}}
		m.Shards = append(m.Shards, sh)
	}
	m.Normalize()
	return m
}

func homeAddress(shards, s uint64) HexAddress {
	var a HexAddress
	binary.BigEndian.PutUint64(a[:8], uint64(s)+uint64(shards)*7)
	a[31] = byte(s)
	return a
}

func TestParseRoundTripAndDefaults(t *testing.T) {
	m := sample(2, 21)
	if m.SlotSeconds != 2 || m.Quorum != 15 || m.Limits.MaxBlockTransactions != 4000 || m.StateCommitment != "state-tree/v1" {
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
	sparse := strings.NewReplacer("slotSeconds: 2\n", "", "quorum: 15\n", "").Replace(string(data))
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
		"limits":   func(m *Manifest) { m.Limits.MaxBlockTransactions = 1 },
		"contract": func(m *Manifest) { m.Contracts.Runtime = "wasi" },
		"delay":    func(m *Manifest) { m.DelaySeconds = 30 },
		"mgmt fee": func(m *Manifest) { m.Management.CreateFee = assetcap.Units(7) },
		"notice":   func(m *Manifest) { m.Management.PublicitySlots++ },
		"new fees": func(m *Manifest) { m.Management.Fees.GasPrice = assetcap.Units(1) },
		"pairs":    func(m *Manifest) { m.Limits.PairMessages = 1 },
		"inbound":  func(m *Manifest) { m.Limits.MaxInboundMessages = 100 },
		"topology": func(m *Manifest) { m.Topology = "" },
		"version":  func(m *Manifest) { m.Version = 5 },
	} {
		m := sample(2, 4)
		change(m)
		if m.PlatformID() == id {
			t.Errorf("%s did not change the platform ID", name)
		}
	}
	// The shard list is dynamic topology: each shard's genesis binds its own
	// members, allocations and fees, the platform ID does not.
	for name, change := range map[string]func(*Manifest){
		"member": func(m *Manifest) { m.Shards[1].Members[3].Key.Bytes = bytes.Repeat([]byte{99}, 32) },
		"order":  func(m *Manifest) { s := m.Shards[0].Members; s[0], s[1] = s[1], s[0] },
		"balance": func(m *Manifest) {
			m.Shards[0].Allocations[0].Amount, _ = m.Shards[0].Allocations[0].Amount.Add(assetcap.Units(1))
		},
		"fees":  func(m *Manifest) { m.Shards[1].Fees.GasPrice = assetcap.Units(1) },
		"grown": func(m *Manifest) { *m = *sample(3, 4) },
	} {
		m := sample(2, 4)
		change(m)
		if m.PlatformID() != id {
			t.Errorf("%s changed the platform ID", name)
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
		"version 5":   {func(m *Manifest) { m.Version = 5 }, "version 5 unsupported"},
		"version 2":   {func(m *Manifest) { m.Version = 2 }, "version 2 unsupported"},
		"delay":       {func(m *Manifest) { m.DelaySeconds = 61 }, "delaySeconds"},
		"neg delay":   {func(m *Manifest) { m.DelaySeconds = -2 }, "delaySeconds"},
		"long delay":  {func(m *Manifest) { m.DelaySeconds = 86402 }, "delaySeconds"},
		"topology":    {func(m *Manifest) { m.Topology = "ring/v1" }, "topology"},
		"pair quota":  {func(m *Manifest) { m.Limits.PairMessages = -1 }, "limits"},
		"inbound":     {func(m *Manifest) { m.Limits.MaxInboundMessages = 15 }, "worst-case inbound 16"},
		"no shards":   {func(m *Manifest) { m.Shards = nil }, "need 1.."},
		"shard order": {func(m *Manifest) { m.Shards[0], m.Shards[1] = m.Shards[1], m.Shards[0] }, "ascending"},
		"shard zero":  {func(m *Manifest) { m.Shards[0].ID = 0 }, "root shard 1"},
		"no root":     {func(m *Manifest) { m.Shards = m.Shards[1:] }, "root shard 1"},
		"orphan":      {func(m *Manifest) { m.Shards[1].ID = 4 }, "before its parent"},
		"late root":   {func(m *Manifest) { m.Shards[0].Activation = 5 }, "root shard 1"},
		"early child": {func(m *Manifest) {
			m.Shards[1].Activation = 5
			m.Shards[1].Allocations = nil
			m.Shards = append(m.Shards, Shard{ID: 4, Members: m.Shards[1].Members})
		}, "before its parent"},
		"created alloc": {func(m *Manifest) { m.Shards[1].Activation = 5 }, "without allocations"},
		"no fee":        {func(m *Manifest) { m.Management.CreateFee = assetcap.Units(0); m.Management.PublicitySlots = 0 }, "createFee"},
		"member count":  {func(m *Manifest) { m.Shards[1].Members = m.Shards[1].Members[:3] }, "members"},
		"duplicate id":  {func(m *Manifest) { m.Shards[1].Members[0].ID = "s0-v00" }, "duplicated"},
		"shared key":    {func(m *Manifest) { m.Shards[1].Members[0].Key = m.Shards[0].Members[0].Key }, "unique"},
		"key size":      {func(m *Manifest) { m.Shards[0].Members[0].Key.Bytes = []byte{1} }, "32-byte"},
		"algorithm":     {func(m *Manifest) { m.Shards[0].Members[0].Key.Algorithm = "rsa" }, "32-byte"},
		"quorum":        {func(m *Manifest) { m.Quorum = 2 }, "quorum"},
		"double alloc": {func(m *Manifest) {
			m.Shards[0].Allocations = append(m.Shards[0].Allocations, m.Shards[0].Allocations[0])
		}, "allocated twice"},
		"zero alloc": {func(m *Manifest) { m.Shards[0].Allocations[0].Amount = assetcap.Units(0) }, "zero"},
		"supply": {func(m *Manifest) {
			m.Shards[0].Allocations[0].Amount = assetcap.MaxAmount
			m.Shards[1].Allocations[0].Amount = assetcap.Units(1)
		}, "2^128-1"},
		"slot": {func(m *Manifest) { m.SlotSeconds = -1 }, "slotSeconds"},
	} {
		m := sample(2, 4)
		c.change(m)
		if e := m.Validate(); e == nil || !strings.Contains(e.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, e, c.want)
		}
	}
}

func TestRotationAndSlots(t *testing.T) {
	m := sample(3, 21)
	sh, _ := m.Shard(2)
	if sh.Expected(1).ID != "s1-v00" || sh.Expected(21).ID != "s1-v20" || sh.Expected(22).ID != "s1-v00" {
		t.Fatal("rotation must be members[(slot-1) % n]")
	}
	if v := sh.Validators(); len(v) != 21 || string(v[5].ID) != "s1-v05" || !bytes.Equal(v[5].Key.Bytes, sh.Members[5].Key.Bytes) {
		t.Fatal("validators")
	}
	if slot, start := m.Slot(m.GenesisTime + 5); slot != 2 || start != m.GenesisTime+4 {
		t.Fatal("slot", slot, start)
	}
	if _, e := m.Shard(4); e == nil {
		t.Fatal("accepted a missing shard")
	}
	if _, e := sh.Member("s0-v00"); e == nil {
		t.Fatal("found a member of another shard")
	}
}

// TestPlatformIDVector pins the canonical manifest encoding: any change to
// field names, order, defaults or the domain changes every shard binding and
// must be deliberate.
func TestPlatformIDVector(t *testing.T) {
	id := sample(2, 4).PlatformID()
	if got := hex.EncodeToString(id[:]); got != platformVector {
		t.Fatalf("platform ID %s, want %s", got, platformVector)
	}
}

func TestDelayAndSlotClock(t *testing.T) {
	for _, c := range []struct {
		slot, delay int64
		k           uint64
	}{{2, 2, 1}, {2, 60, 30}, {1, 1, 1}, {3, 60, 20}} {
		m := sample(2, 4)
		m.SlotSeconds, m.DelaySeconds = c.slot, c.delay
		if e := m.Validate(); e != nil {
			t.Fatal(e)
		}
		k := m.Delay()
		if k != c.k {
			t.Fatalf("K=%d, want %d", k, c.k)
		}
		for _, h := range []uint64{0, k - 1, k, k + 1} {
			ref, ok := m.ReferenceHeight(h)
			if want := h >= k; ok != want || ok && ref != h-k {
				t.Fatalf("K=%d h=%d: ref=%d ok=%v", k, h, ref, ok)
			}
			l, _ := m.Layout(1)
			for i, c := range l.Chains {
				c.Genesis = core.ID(string(bytes.Repeat([]byte{1}, 32)))
				l.Chains[i] = c
			}
			if edge := l.Edge(h, shardcap.Left); (edge.State == shardcap.Referencing) != ok || ok && edge.Target != ref {
				t.Fatalf("layout disagrees with manifest at h=%d: %+v", h, edge)
			}
		}
	}
	m := sample(2, 4)
	if m.Delay() != 30 || m.DelaySeconds != 60 || m.Topology != TopologyBinaryTree {
		t.Fatalf("defaults: %+v", m)
	}
	for h, want := range map[uint64]int64{0: m.GenesisTime, 1: m.GenesisTime + 2, 30: m.GenesisTime + 60} {
		if got, e := m.SlotTime(h); e != nil || got != want {
			t.Fatalf("SlotTime(%d)=%d,%v want %d", h, got, e, want)
		}
	}
	for _, h := range []uint64{^uint64(0), 1 << 63, (1<<63-1-uint64(m.GenesisTime))/2 + 1} {
		if _, e := m.SlotTime(h); e == nil {
			t.Fatalf("SlotTime(%d) did not overflow", h)
		}
	}
	if _, e := m.SlotTime((1<<63 - 1 - uint64(m.GenesisTime)) / 2); e != nil {
		t.Fatal("largest height rejected", e)
	}
}

func TestBinaryTreeTopology(t *testing.T) {
	cases := map[uint64]map[uint64][]uint64{
		1: {1: nil},
		2: {1: {2}, 2: {1}},
		7: {1: {2, 3}, 2: {1, 4, 5}, 3: {1, 6, 7}, 4: {2}, 5: {2}, 6: {3}, 7: {3}},
	}
	for n, want := range cases {
		m := sample(n, 1)
		for id, w := range want {
			if got := m.Neighbors(id); fmt.Sprint(got) != fmt.Sprint(w) {
				t.Fatalf("N=%d neighbors(%d)=%v want %v", n, id, got, w)
			}
		}
	}
	for n := uint64(1); n <= 64; n++ {
		m := sample(n, 1)
		edges := 0
		for id := uint64(1); id <= n; id++ {
			nb := m.Neighbors(id)
			for i, x := range nb {
				if x == id || x > n || i > 0 && x <= nb[i-1] {
					t.Fatalf("N=%d neighbors(%d)=%v", n, id, nb)
				}
				if !containsID(m.Neighbors(x), id) {
					t.Fatalf("N=%d edge %d-%d not symmetric", n, id, x)
				}
				if m.EdgeLimit(id, x) != m.EdgeLimit(x, id) || m.EdgeLimit(id, x) == 0 {
					t.Fatalf("N=%d edge %d-%d limits", n, id, x)
				}
			}
			edges += len(nb)
			// Every destination is reached along neighbors in tree distance.
			for dst := uint64(1); dst <= n; dst++ {
				if dst == id {
					continue
				}
				x, hops := id, 0
				for x != dst && hops <= 64 {
					next := shardcap.NextHop(x, dst)
					if !containsID(m.Neighbors(x), next) {
						t.Fatalf("N=%d NextHop(%d,%d)=%d not a neighbor", n, x, dst, next)
					}
					x, hops = next, hops+1
				}
				if x != dst || hops != treeDistance(id, dst) {
					t.Fatalf("N=%d route %d→%d took %d hops", n, id, dst, hops)
				}
			}
		}
		if edges != 2*int(n-1) {
			t.Fatalf("N=%d has %d directed edges, a tree has %d", n, edges, 2*(n-1))
		}
	}
	// Documented route 3→1→0→2→6.
	m := sample(7, 1)
	if r := []uint64{shardcap.NextHop(4, 7), shardcap.NextHop(2, 7), shardcap.NextHop(1, 7), shardcap.NextHop(3, 7)}; fmt.Sprint(r) != "[2 1 3 7]" {
		t.Fatalf("route 3→6: %v", r)
	}
	// Worst-case loads with the default quota of 16 per pair.
	if m.EdgeLimit(2, 1) != 3*4*16 || m.EdgeLimit(4, 2) != 1*6*16 || m.inbound(1) != 2*192 || m.inbound(4) != 96 {
		t.Fatalf("edge loads %d %d %d", m.EdgeLimit(2, 1), m.EdgeLimit(4, 2), m.inbound(1))
	}
	if l := sample(2, 1); l.EdgeLimit(1, 2) != 16 {
		t.Fatal("two-shard edge")
	}
}

func TestCapacityRejectsOverloadedPlatforms(t *testing.T) {
	m := sample(64, 1)
	if e := m.Validate(); e == nil || !strings.Contains(e.Error(), "maxInboundMessages") {
		t.Fatalf("64 shards at 16/pair accepted: %v", e)
	}
	m.Limits.PairMessages, m.Limits.MaxInboundMessages = 1, 2527
	if e := m.Validate(); e != nil {
		t.Fatal(e)
	}
	l, e := m.Layout(1)
	if e != nil || l.Delay != 30 || l.PairMessages != 1 || len(l.Chains) != 64 || l.Platform != m.PlatformID() {
		t.Fatalf("layout %+v %v", l, e)
	}
	for i, c := range l.Chains {
		c.Genesis = core.ID(string(bytes.Repeat([]byte{1}, 32)))
		l.Chains[i] = c
	}
	// The layout's per-slot limits agree with the manifest's edge loads.
	if l.Edge(0, shardcap.Left).Limit != m.EdgeLimit(1, 2) || m.EdgeLimit(1, 2) != 32*32 {
		t.Fatalf("edge 0–1 limit %d vs %d", l.Edge(0, shardcap.Left).Limit, m.EdgeLimit(1, 2))
	}
	if _, e = m.Layout(65); e == nil {
		t.Fatal("layout of a missing shard")
	}
	m.Limits.PairMessages = 1 << 62
	if m.EdgeLimit(1, 2) != ^uint64(0) || m.inbound(1) != ^uint64(0) {
		t.Fatal("edge load did not saturate")
	}
	big := &Manifest{Version: Version, Name: "big", GenesisTime: 1, Shards: make([]Shard, MaxShards+1)}
	big.Normalize()
	if e := big.Validate(); e == nil || !strings.Contains(e.Error(), "1..65536 shards") {
		t.Fatalf("accepted %d shards: %v", len(big.Shards), e)
	}
}

func containsID(s []uint64, x uint64) bool {
	for _, v := range s {
		if v == x {
			return true
		}
	}
	return false
}

func treeDistance(a, b uint64) int {
	d := 0
	for a != b {
		if a > b {
			a = a / 2
		} else {
			b = b / 2
		}
		d++
	}
	return d
}

const platformVector = "ab60f4b01e80d45bb5d3c48e17737e1260b6dc437ced188926399b1d7ab7c4d4"

// TestPerChainAllocationsAndFees: one address funded on every chain, each
// allocation counted toward the supply; fees per chain and height.
func TestPerChainAllocationsAndFees(t *testing.T) {
	m := sample(3, 4)
	same := homeAddress(3, 0)
	for i := range m.Shards {
		m.Shards[i].Allocations = []Allocation{{Address: same, Amount: assetcap.AmountFromParts(1<<61, 0)}}
	}
	if e := m.Validate(); e != nil {
		t.Fatal("same address on several chains rejected:", e)
	}
	m.Shards[2].Allocations[0].Amount = assetcap.MaxAmount
	if e := m.Validate(); e == nil || !strings.Contains(e.Error(), "2^128-1") {
		t.Fatalf("supply across chains: %v", e)
	}
	m = sample(2, 4)
	m.Shards[0].Fees = Fees{GasPrice: assetcap.Units(1)}
	m.Shards[1].Fees = Fees{GasPrice: assetcap.Units(5)}
	data, _ := m.Marshal()
	back, e := Parse(data)
	if e != nil || back.Shards[0].Fees != m.Shards[0].Fees || back.PlatformID() != m.PlatformID() {
		t.Fatalf("fees round trip: %v", e)
	}

}

func TestElectionSeatCount(t *testing.T) {
	m := sample(2, 4)
	m.Election = &Election{TermSlots: 100, Seats: 4, MinSelfStake: assetcap.Units(1), RootMinSelfStake: assetcap.Units(2)}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	m.Election.Seats = 0
	if err := m.Validate(); err == nil {
		t.Fatal("accepted zero seats")
	}
}

func TestNoticeRoundsUpToFullDay(t *testing.T) {
	m := Manifest{SlotSeconds: 7}
	m.Normalize()
	if m.Management.PublicitySlots != 12343 {
		t.Fatal(m.Management.PublicitySlots)
	}
}

func TestBatchBFTTiming(t *testing.T) {
	m := sample(1, 21)
	m.Profile = "account-batchbft"
	m.DelaySeconds = 0
	m.Election = &Election{Seats: 21, MinSelfStake: m.Management.CreateFee, RootMinSelfStake: m.Management.CreateFee}
	m.Normalize()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if m.DelaySeconds != 300 || m.Delay() != 150 || m.CheckpointSlots != 24 || m.Election.TermSlots != 480 {
		t.Fatal("BatchBFT defaults")
	}
	m.Management.PublicitySlots = 24
	base := m.PlatformID()
	legacy := *m
	legacy.DelaySeconds = 120
	legacy.CheckpointSlots = 0
	el := *m.Election
	el.TermSlots = 240
	legacy.Election = &el
	raw, err := legacy.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	old, err := Parse(raw)
	if err != nil || old.CheckpointSlots != 24 || old.PlatformID() != legacy.PlatformID() {
		t.Fatalf("implicit legacy batch changed identity: %v", err)
	}
	for _, tc := range []struct {
		slot, delay         int64
		batch, term, notice uint64
		valid               bool
	}{
		{2, 120, 24, 240, 24, true},
		{2, 300, 16, 480, 24, true},
		{2, 302, 24, 480, 24, true},
		{2, 48, 24, 480, 24, true},
		{2, 300, 16, 1 << 53, 24, false},
		{3, 300, 24, 480, 24, true},
		{2, 300, 24, 504, 24, true},
		{2, 3600, 24, 3648, 24, true},
		{0, 300, 24, 480, 24, false},
		{2, 301, 24, 480, 24, false},
		{2, 46, 24, 480, 24, false},
		{2, 300, 1, 480, 24, false},
		{2, 300, 24, 481, 24, false},
		{2, 300, 24, 240, 24, false},
		{2, 288, 24, 288, 24, false},
		{2, 300, 24, 480, 23, false},
		{1, 1025, 1025, 4100, 1025, false},
	} {
		n := *m
		el := *m.Election
		n.Election = &el
		n.SlotSeconds, n.DelaySeconds, n.CheckpointSlots, el.TermSlots, n.Management.PublicitySlots = tc.slot, tc.delay, tc.batch, tc.term, tc.notice
		if err := n.Validate(); (err == nil) != tc.valid {
			t.Fatalf("%+v: %v", tc, err)
		}
		if !tc.valid {
			continue
		}
		raw, err := n.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		restored, err := Parse(raw)
		if err != nil || restored.PlatformID() != n.PlatformID() || n.PlatformID() == base {
			t.Fatalf("timing identity %+v: %v", tc, err)
		}
	}
	poa := sample(1, 21)
	if poa.DelaySeconds != 60 || poa.CheckpointSlots != 0 {
		t.Fatal("changed PoA defaults")
	}
	poa.CheckpointSlots = 24
	if poa.Validate() == nil {
		t.Fatal("accepted BatchBFT setting on PoA")
	}
}
