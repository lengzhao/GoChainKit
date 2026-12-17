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
	return Envelope{Version: EnvelopeVersion, Kind: KindTransfer, Platform: fill(0xaa), Origin: origin, OriginTx: fill(byte(amount)), Dst: dst, NextHop: next,
		Payload: Transfer{From: fill(1), To: fill(1), Amount: assetcap.Units(amount)}.Encode()}
}

func TestEnvelopeEncodingVector(t *testing.T) {
	m := Envelope{Version: 3, Kind: KindTransfer, Platform: fill(0xaa), Origin: 4, OriginTx: fill(7), Dst: 7, NextHop: 2, Payload: Transfer{From: fill(1), To: fill(2), Amount: assetcap.Units(100)}.Encode()}
	enc := m.Encode()
	if len(enc) != envelopeHeader+TransferSize || hex.EncodeToString(enc[:3]) != "030001" || hex.EncodeToString(enc[75:99]) != "000000000000000000000007000000000000000200000050" {
		t.Fatalf("encoding %x", enc)
	}
	back, e := DecodeEnvelope(enc)
	if e != nil || !bytes.Equal(back.Encode(), enc) {
		t.Fatal("round trip", e)
	}
	if got := hex.EncodeToString(OutRoot(fill(0xaa), 4, 100, 2, []Envelope{m})); got != oneMessageVector {
		t.Fatalf("out root %s, want %s", got, oneMessageVector)
	}
	if got := hex.EncodeToString(OutRoot(fill(0xaa), 4, 100, 2, nil)); got != emptyListVector {
		t.Fatalf("empty out root %s, want %s", got, emptyListVector)
	}
	for name, bad := range map[string]func(*Envelope){
		"version":      func(m *Envelope) { m.Version = 2 },
		"unknown kind": func(m *Envelope) { m.Kind = 9 },
		"zero amount":  func(m *Envelope) { m.Payload = Transfer{From: fill(1)}.Encode() },
		"short":        func(m *Envelope) { m.Payload = m.Payload[:71] },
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
		if _, e := DecodeEnvelope(v.Encode()); e == nil {
			t.Errorf("%s decoded", name)
		}
	}
	if _, e := DecodeEnvelope(append(bytes.Clone(enc), 0)); e == nil {
		t.Fatal("trailing byte accepted")
	}
	if _, e := DecodeEnvelope(enc[:envelopeHeader-1]); e == nil {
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
		if down.State != c.state || up.State != c.state || c.state == Referencing && (down.Target != c.target || up.Target != c.target) {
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

func TestOutputsAndVerifyList(t *testing.T) {
	l := tree7(2, 30)
	msgs := []Envelope{envelope(2, 7, 1, 1), envelope(2, 4, 4, 2), envelope(6, 4, 4, 3)}
	outs, e := l.Outputs(100, msgs)
	if e != nil || len(outs[Parent]) != 1 || len(outs[Left]) != 2 || outs[Right] != nil || outs[Left][1].Origin != 6 {
		t.Fatalf("outputs %+v %v", outs, e)
	}
	for name, bad := range map[string]Envelope{
		"not neighbor": envelope(2, 7, 3, 1),
		"platform":     func() Envelope { m := envelope(2, 7, 1, 1); m.Platform[0] = 0; return m }(),
		"kind":         func() Envelope { m := envelope(2, 7, 1, 1); m.Kind = 7; return m }(),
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
	root := OutRoot(l.Platform, 2, 100, 4, outs[Left])
	if e := VerifyList(l.Platform, 2, 100, 4, root, outs[Left]); e != nil {
		t.Fatal(e)
	}
	empty := OutRoot(l.Platform, 2, 100, 5, nil)
	if e := VerifyList(l.Platform, 2, 100, 5, empty, nil); e != nil {
		t.Fatal("empty list", e)
	}
	left := outs[Left]
	for name, f := range map[string]func() error{
		"drop": func() error { return VerifyList(l.Platform, 2, 100, 4, root, left[:1]) },
		"add": func() error {
			return VerifyList(l.Platform, 2, 100, 4, root, append(append([]Envelope{}, left...), left[0]))
		},
		"reorder":        func() error { return VerifyList(l.Platform, 2, 100, 4, root, []Envelope{left[1], left[0]}) },
		"forged empty":   func() error { return VerifyList(l.Platform, 2, 100, 4, root, nil) },
		"direction":      func() error { return VerifyList(l.Platform, 2, 100, 5, root, left) },
		"slot":           func() error { return VerifyList(l.Platform, 2, 101, 4, root, left) },
		"source":         func() error { return VerifyList(l.Platform, 3, 100, 4, root, left) },
		"platform":       func() error { return VerifyList(fill(0xab), 2, 100, 4, root, left) },
		"empty for full": func() error { return VerifyList(l.Platform, 2, 100, 5, root, nil) },
		"changed amount": func() error {
			m := append([]Envelope{}, left...)
			m[0] = envelope(2, 4, 4, 9)
			return VerifyList(l.Platform, 2, 100, 4, root, m)
		},
	} {
		if f() == nil {
			t.Errorf("%s accepted", name)
		}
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
	oneMessageVector = "f25f9baa923f1d85ef56323a7768dfef6761017bcf8127650d9908ece02e3af4"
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
	got, err := DecodeEnvelope(m.Encode())
	if err != nil || got.Origin != last || got.Dst != last>>1 || got.NextHop != last>>1 {
		t.Fatal(got, err)
	}
	if bytes.Equal(OutRoot(m.Platform, last, 1, m.NextHop, nil), OutRoot(m.Platform, last>>32, 1, m.NextHop, nil)) {
		t.Fatal("high source bits lost")
	}
}

func TestCallEnvelope(t *testing.T) {
	c := Call{Contract: [32]byte{7}, Gas: 50_000, Input: []byte(`{"function":"Pong","args":[]}`)}
	m := Envelope{Version: EnvelopeVersion, Kind: KindCall, Origin: 2, OriginTx: [HashSize]byte{1}, Seq: 3, Dst: 4, NextHop: 4, Payload: c.Encode()}
	got, err := DecodeEnvelope(m.Encode())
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
	tr := Envelope{Version: EnvelopeVersion, Kind: KindTransfer, Origin: 2, Dst: 4, NextHop: 4, Seq: 1, Payload: Transfer{Amount: assetcap.Units(1)}.Encode()}
	if tr.Validate() == nil {
		t.Fatal("transfer with seq accepted")
	}
	for name, p := range map[string][]byte{"empty input": Call{Gas: 1}.Encode(), "zero gas": Call{Input: []byte{1}}.Encode(), "short": {1}} {
		bad := m
		bad.Payload = p
		if bad.Validate() == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}
