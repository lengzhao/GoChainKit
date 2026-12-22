package shard

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	"github.com/lengzhao/GoChainKit/core"
)

func fill(b byte) (out [32]byte) {
	for i := range out {
		out[i] = b
	}
	return
}

func genesisIDs(n int) []core.ID {
	out := make([]core.ID, n)
	for i := range out {
		out[i] = core.ID(string(bytes.Repeat([]byte{byte(100 + i)}, 32)))
	}
	return out
}

// activate sets shard id's activation slot in l.
func activate(l *Layout, id, slot uint64) {
	c := l.Chains[id]
	c.Activation = slot
	l.Chains[id] = c
}

// tree7 is shard self of a seven-shard tree, every shard active from slot 0.
func tree7(self uint64, k uint64) *Layout {
	return &Layout{Platform: fill(0xaa), Shard: self, Delay: k, PairMessages: 16, Chains: Table(make([]uint64, 7), genesisIDs(7))}
}

func envelope(origin, dst, next uint64, amount uint64) Envelope {
	return Envelope{Version: EnvelopeVersion, Platform: fill(0xaa), Origin: origin, OriginTx: fill(byte(amount)), Dst: dst, NextHop: next,
		Payload: testCall(Transfer{From: fill(1), To: fill(1), Amount: assetcap.Units(amount)}.Encode())}
}

func TestEnvelopeEncodingVector(t *testing.T) {
	m := Envelope{Version: EnvelopeVersion, Platform: fill(0xaa), Origin: 4, OriginTx: fill(7), Dst: 7, NextHop: 2, Payload: testCall(Transfer{From: fill(1), To: fill(2), Amount: assetcap.Units(100)}.Encode())}
	enc := m.Encode()
	if len(enc) != envelopeHeader+callHeader+TransferSize || hex.EncodeToString(enc[40:56]) != "00000000000000000000000700000098" {
		t.Fatalf("encoding %x", enc)
	}
	back, e := DecodeEnvelope(enc, m.Platform, 0)
	if e != nil || !bytes.Equal(back.Encode(), enc) {
		t.Fatal("round trip", e)
	}
	for name, bad := range map[string]func(*Envelope){

		"invalid seq": func(m *Envelope) { m.Seq = MaxCallsPerTransaction },
		"zero amount": func(m *Envelope) { m.Payload = Transfer{From: fill(1)}.Encode() },
		"short":       func(m *Envelope) { m.Payload = m.Payload[:71] },
		// A 64-bit amount payload (72 bytes) of the old format.
		"legacy u64": func(m *Envelope) { m.Payload = m.Payload[:72] },
		"huge":       func(m *Envelope) { m.Payload = make([]byte, MaxPayload+1) },
		"loop":       func(m *Envelope) { m.Dst = m.Origin },
	} {
		v := m
		v.Payload = bytes.Clone(m.Payload)
		bad(&v)
		if v.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
		if _, e := DecodeEnvelope(v.Encode(), m.Platform, 0); e == nil {
			t.Errorf("%s decoded", name)
		}
	}
	if _, e := DecodeEnvelope(append(bytes.Clone(enc), 0), m.Platform, 0); e == nil {
		t.Fatal("trailing byte accepted")
	}
	if _, e := DecodeEnvelope(enc[:envelopeHeader-1], m.Platform, 0); e == nil {
		t.Fatal("truncated header accepted")
	}
}

func TestNeighborsAndEdgesWithoutActivation(t *testing.T) {
	want := map[uint64][3]string{1: {"-", "2", "3"}, 2: {"1", "4", "5"}, 3: {"1", "6", "7"}, 4: {"2", "-", "-"}, 7: {"3", "-", "-"}}
	for self, w := range want {
		l := tree7(self, 30)
		if e := l.Validate(); e != nil {
			t.Fatal(e)
		}
		for d := range Directions {
			got := "-"
			if e := l.Edge(0, d); e.State != Absent {
				got = fmt.Sprint(e.Neighbor)
			}
			if got != w[d] {
				t.Fatalf("shard %d direction %d: %s, want %s", self, d, got, w[d])
			}
		}
	}
	// N=1: no edges at all; N=2: one edge each way.
	solo := &Layout{Shard: 1, Platform: fill(1), Delay: 1, PairMessages: 1, Chains: Table([]uint64{0}, genesisIDs(1))}
	for d := range Directions {
		if solo.Edge(5, d).State != Absent {
			t.Fatal("solo shard has an edge")
		}
	}
	two := &Layout{Platform: fill(1), Shard: 2, Delay: 1, PairMessages: 3, Chains: Table([]uint64{0, 0}, genesisIDs(2))}
	if e := two.Edge(0, Parent); e.State != Early || e.Neighbor != 1 || e.Limit != 3 {
		t.Fatalf("two-shard edge %+v", e)
	}
	// K=1 and K=30 around the reference window (initial shards: E=0).
	for _, k := range []uint64{1, 30} {
		l := tree7(2, k)
		for _, slot := range []uint64{0, k - 1, k, k + 1} {
			e := l.Edge(slot, Left)
			if slot < k && (e.State != Early || e.Target != 0) || slot >= k && (e.State != Referencing || e.Target != slot-k) {
				t.Fatalf("K=%d slot %d: %+v", k, slot, e)
			}
		}
	}
	// Worst-case limits: edge 1–0 carries 3×4 pairs, edge 3–1 1×6 pairs.
	if l := tree7(2, 30); l.Edge(0, Parent).Limit != 12*16 || l.Edge(0, Left).Limit != 6*16 {
		t.Fatalf("limits %d %d", l.Edge(0, Parent).Limit, l.Edge(0, Left).Limit)
	}
	if _, e := (&Layout{Shard: 1, Chains: Table([]uint64{1}, nil)}).Slot(^uint64(0)); e == nil {
		t.Fatal("slot overflow accepted")
	}
}

// TestActivationWindow: shard 8 (left child of 4) activates at slot E. The
// edge exists from E, references start at E+K (to slot E: shard 8's genesis
// seen from 4, shard 4's block at E seen from 8), and S2 checks reverse
// references from E+2K. Existing chains keep their binding.
func TestActivationWindow(t *testing.T) {
	const e, k = 50, 30
	act := append(make([]uint64, 7), e)
	old := tree7(4, k)
	grown := &Layout{Platform: old.Platform, Shard: 4, Delay: k, PairMessages: 16, Chains: Table(act, genesisIDs(8))}
	child := &Layout{Platform: old.Platform, Shard: 8, Delay: k, PairMessages: 16, Chains: Table(act, genesisIDs(8))}
	if !bytes.Equal(old.Binding(), grown.Binding()) {
		t.Fatal("appending a chain changed an existing binding")
	}
	if bytes.Equal(child.Binding(), (&Layout{Platform: old.Platform, Shard: 8, Delay: k, PairMessages: 16, Chains: Table(append(make([]uint64, 7), e+1), genesisIDs(8))}).Binding()) {
		t.Fatal("activation slot outside the new chain's binding")
	}
	if s, _ := child.Slot(0); s != e {
		t.Fatal("local height 0 of the new chain is slot E")
	}
	cases := []struct {
		slot   uint64
		state  LinkState
		target uint64
	}{{e - 1, Absent, 0}, {e, Early, 0}, {e + k - 1, Early, 0}, {e + k, Referencing, e}, {e + k + 1, Referencing, e + 1}, {e + 2*k, Referencing, e + k}}
	for _, c := range cases {
		down, up := grown.Edge(c.slot, Left), child.Edge(c.slot, Parent)
		wantUp := c.state
		if c.slot >= e {
			wantUp = Referencing
		}
		if down.State != c.state || up.State != wantUp || c.state == Referencing && down.Target != c.target || wantUp == Referencing && up.Target != c.slot-k {
			t.Fatalf("slot %d: parent side %+v, child side %+v", c.slot, down, up)
		}
		if c.state != Absent && (down.Neighbor != 8 || up.Neighbor != 4 || down.Start != e || up.Start != e) {
			t.Fatalf("slot %d edge ends %+v %+v", c.slot, down, up)
		}
	}
	// Other edges see the new shard in their worst-case load only from E.
	if before, after := grown.Edge(e-1, Parent).Limit, grown.Edge(e, Parent).Limit; before != 1*6*16 || after != 2*6*16 {
		t.Fatalf("edge 3–1 load %d → %d", before, after)
	}
	if e := child.Edge(e-1, Parent); e.State != Absent {
		t.Fatal("edge before the chain exists")
	}
}

func TestOutputs(t *testing.T) {
	l := tree7(2, 30)
	msgs := []Envelope{envelope(2, 7, 1, 1), envelope(2, 4, 4, 2), envelope(6, 4, 4, 3)}
	outs, e := l.Outputs(100, msgs)
	if e != nil || len(outs[Parent]) != 1 || len(outs[Left]) != 2 || outs[Right] != nil || outs[Left][1].Origin != 6 {
		t.Fatalf("outputs %+v %v", outs, e)
	}
	for name, bad := range map[string]Envelope{
		"not neighbor": envelope(2, 7, 3, 1),
		"platform":     func() Envelope { m := envelope(2, 7, 1, 1); m.Platform[0] = 0; return m }(),
		"kind":         func() Envelope { m := envelope(2, 7, 1, 1); m.Seq = MaxCallsPerTransaction; return m }(),
	} {
		if _, e := l.Outputs(100, []Envelope{bad}); e == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Edge 3–1 carries 6 messages per slot with a pair quota of 1: one for
	// each destination. The pair quota is what keeps every edge in budget.
	tight := tree7(4, 30)
	tight.PairMessages = 1
	full := make([]Envelope, 0, 6)
	for dst := uint64(1); dst <= 7; dst++ {
		if dst != 4 {
			full = append(full, envelope(4, dst, 2, uint64(dst+1)))
		}
	}
	if outs, e := tight.Outputs(100, full); e != nil || uint64(len(outs[Parent])) != tight.Edge(100, Parent).Limit {
		t.Fatalf("full edge: %v", e)
	}
	if _, e := tight.Outputs(100, append(full, envelope(4, 1, 2, 99))); e == nil || !strings.Contains(e.Error(), "pair 4→1 exceeds 1") {
		t.Fatalf("pair quota: %v", e)
	}
}

func TestLayoutValidate(t *testing.T) {
	for name, change := range map[string]func(*Layout){
		"delay":      func(l *Layout) { l.Delay = 0 },
		"pairs":      func(l *Layout) { l.PairMessages = 0 },
		"self":       func(l *Layout) { l.Shard = 8 },
		"genesis":    func(l *Layout) { l.Chains[4] = Chain{} },
		"short id":   func(l *Layout) { l.Chains[4] = Chain{Genesis: "short"} },
		"activation": func(l *Layout) { delete(l.Chains, 2) },
		"zero":       func(l *Layout) { l.Chains[0] = Chain{} },
		"root late":  func(l *Layout) { activate(l, 1, 1) },
		"orphan":     func(l *Layout) { l.Chains[16] = Chain{} },
		"early":      func(l *Layout) { activate(l, 3, 10); activate(l, 6, 9) },
	} {
		l := tree7(2, 30)
		change(l)
		if l.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	base := tree7(2, 30)
	for name, change := range map[string]func(*Layout){
		"platform": func(l *Layout) { l.Platform[0] = 1 },
		"shard":    func(l *Layout) { l.Shard = 3 },
		"delay":    func(l *Layout) { l.Delay = 1 },
		"pairs":    func(l *Layout) { l.PairMessages = 2 },
	} {
		l := tree7(2, 30)
		change(l)
		if bytes.Equal(l.Binding(), base.Binding()) {
			t.Errorf("%s did not change the binding", name)
		}
	}
	l := tree7(2, 30)
	l.Chains[1] = Chain{Genesis: core.ID(string(bytes.Repeat([]byte{9}, 32)))}
	activate(l, 6, 9) // another shard's activation
	if !bytes.Equal(l.Binding(), base.Binding()) {
		t.Fatal("genesis IDs and other activations must stay out of the binding")
	}
}

const (
	oneMessageVector = "94289c93892d6d5d4d4925e7fc7877058650c21ec1faa08af845deaaaed6cdae"
	emptyListVector  = "77783c9a91d75d033badcfd578f076dfd47390185c16c43f0f08457add4787cc"
)

func TestOneBasedShardIDBoundaries(t *testing.T) {
	const last = ^uint64(0)
	for _, tc := range []struct {
		id        uint64
		direction int
		want      uint64
	}{
		{0, Left, 0}, {0, Right, 0}, {1, Parent, 0}, {1, Left, 2}, {1, Right, 3},
		{last >> 1, Right, last}, {last, Parent, last >> 1}, {1 << 63, Left, 0}, {last, Right, 0},
	} {
		if n, ok := Neighbor(tc.id, tc.direction); n != tc.want || ok != (tc.want != 0) {
			t.Fatalf("neighbor(%d,%d) = %d,%t", tc.id, tc.direction, n, ok)
		}
	}
	if p := Path(1, 13); fmt.Sprint(p) != "[1 3 6 13]" {
		t.Fatal(p)
	}
	if p := Path(1, last); len(p) != 64 || NextHop(1, last) != 3 {
		t.Fatal(p)
	}
	if tree7(0, 1).Validate() == nil {
		t.Fatal("accepted shard zero")
	}
	m := envelope(last, last>>1, last>>1, 1)
	got, err := DecodeEnvelope(m.Encode(), m.Platform, 0)
	if err != nil || got.Origin != last || got.Dst != last>>1 || got.NextHop != last>>1 {
		t.Fatal(got, err)
	}

}

func TestCallEnvelope(t *testing.T) {
	c := Call{From: fill(1), Contract: [32]byte{7}, Gas: 50_000, Input: []byte(`{"function":"Pong","args":[]}`)}
	m := Envelope{Version: EnvelopeVersion, Origin: 2, OriginTx: [HashSize]byte{1}, Seq: 3, Dst: 4, NextHop: 4, Payload: c.Encode()}
	got, err := DecodeEnvelope(m.Encode(), m.Platform, 0)
	if err != nil || got.Seq != 3 || got.ID() != m.ID() {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	back, err := DecodeCall(got.Payload)
	if err != nil || back.Contract != c.Contract || back.Gas != c.Gas || string(back.Input) != string(c.Input) {
		t.Fatalf("call: %+v %v", back, err)
	}
	// The sequence number is part of the identity; transfers have only 0.
	other := m
	other.Seq = 4
	if other.ID() == m.ID() {
		t.Fatal("seq must enter the message ID")
	}
	tr := Envelope{Version: EnvelopeVersion, Origin: 2, Dst: 4, NextHop: 4, Seq: MaxCallsPerTransaction, Payload: testCall(Transfer{Amount: assetcap.Units(1)}.Encode())}
	if tr.Validate() == nil {
		t.Fatal("excessive sequence accepted")
	}
	for name, p := range map[string][]byte{"empty input": Call{Gas: 1}.Encode(), "missing addresses": Call{Input: []byte{1}}.Encode(), "short": {1}} {
		bad := m
		bad.Payload = p
		if bad.Validate() == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestWireMessageContextAndForwarding(t *testing.T) {
	m := envelope(4, 7, 2, 19)
	raw := m.Encode()
	if len(raw) != 56+callHeader+TransferSize {
		t.Fatal(len(raw))
	}
	for from, to := range map[uint64]uint64{4: 2, 2: 1, 1: 3, 3: 7} {
		hop, err := DecodeEnvelope(raw, m.Platform, from)
		if err != nil || hop.NextHop != to || hop.ID() != m.ID() || !bytes.Equal(hop.Encode(), raw) {
			t.Fatalf("hop %d -> %d: %+v %v", from, to, hop, err)
		}
	}
	other, err := DecodeEnvelope(raw, fill(9), 4)
	if err != nil || other.ID() == m.ID() {
		t.Fatal("platform must bind the message ID")
	}
}

func testCall(in []byte) []byte { return Call{From: fill(1), Contract: fill(1), Input: in}.Encode() }
func testTransfer(data []byte) (Transfer, error) {
	c, err := DecodeCall(data)
	if err != nil {
		return Transfer{}, err
	}
	return DecodeTransfer(c.Input)
}

func TestFrozenTopologyAndOutput(t *testing.T) {
	cfg := &Layout{Shard: 1, Platform: fill(1), Delay: 3, PairMessages: 2, Chains: Table([]uint64{0, 0}, genesisIDs(2))}
	l := cfg.Freeze()
	delete(cfg.Chains, 2)
	if !l.SameTopology(l.Clone()) || l.SameTopology(cfg.Freeze()) || l.Genesis(2) == "" {
		t.Fatal("snapshot identity or isolation")
	}
	var out OutputBuilder
	m := Envelope{Version: EnvelopeVersion, Platform: l.Platform, Origin: 1, OriginTx: fill(2), Dst: 2, NextHop: 2, Payload: testCall([]byte{7})}
	for i := range 2 {
		m.Seq = uint32(i)
		raw, err := out.Append(l, 1, m)
		if err != nil || !bytes.Equal(raw, m.Encode()) || &raw[0] != &out.Lists[Left][i][0] {
			t.Fatal("output encoding", err)
		}
	}
	if _, err := out.Append(l, 1, m); err == nil || len(out.Lists[Left]) != 2 {
		t.Fatal("exceeded quota")
	}
}

func TestLaunchRoute(t *testing.T) {
	l := Layout{Delay: 3, Chains: map[uint64]Chain{1: {}, 2: {}, 3: {}, 7: {Activation: 100}, 14: {Activation: 130}, 15: {Activation: 130}}}
	for _, step := range []struct{ node, slot uint64 }{{1, 124}, {3, 127}, {7, 130}} {
		l.Shard = step.node
		got := l.Launches(step.slot)
		if len(got) != 2 || got[0] != 14 || got[1] != 15 || len(l.Launches(step.slot-1)) != 0 || len(l.Launches(step.slot+1)) != 0 {
			t.Fatalf("%+v: %v", step, got)
		}
	}
	l.Shard = 2
	if len(l.Launches(127)) != 0 {
		t.Fatal("sibling received launch")
	}
}
