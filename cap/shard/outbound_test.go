package shard

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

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

// tree7 is shard self of a seven-shard tree, every shard active from slot 0.
func tree7(self uint32, k uint64) *Layout {
	return &Layout{Platform: fill(0xaa), Shard: self, Delay: k, PairMessages: 16, Activation: make([]uint64, 7), Genesis: genesisIDs(7)}
}

func envelope(origin, dst, next uint32, amount uint64) Envelope {
	return Envelope{Version: EnvelopeVersion, Kind: KindTransfer, Platform: fill(0xaa), Origin: origin, OriginTx: fill(byte(amount)), Dst: dst, NextHop: next,
		Payload: Transfer{From: fill(1), To: fill(1), Amount: amount}.Encode()}
}

func TestEnvelopeEncodingVector(t *testing.T) {
	m := Envelope{Version: 1, Kind: KindTransfer, Platform: fill(0xaa), Origin: 3, OriginTx: fill(7), Dst: 6, NextHop: 1, Payload: Transfer{From: fill(1), To: fill(2), Amount: 100}.Encode()}
	enc := m.Encode()
	if len(enc) != envelopeHeader+TransferSize || hex.EncodeToString(enc[:3]) != "010001" || hex.EncodeToString(enc[71:83]) != "000000060000000100000048" {
		t.Fatalf("encoding %x", enc)
	}
	back, e := DecodeEnvelope(enc)
	if e != nil || !bytes.Equal(back.Encode(), enc) {
		t.Fatal("round trip", e)
	}
	if got := hex.EncodeToString(OutRoot(fill(0xaa), 3, 100, 1, []Envelope{m})); got != oneMessageVector {
		t.Fatalf("out root %s, want %s", got, oneMessageVector)
	}
	if got := hex.EncodeToString(OutRoot(fill(0xaa), 3, 100, 1, nil)); got != emptyListVector {
		t.Fatalf("empty out root %s, want %s", got, emptyListVector)
	}
	for name, bad := range map[string]func(*Envelope){
		"version":      func(m *Envelope) { m.Version = 2 },
		"unknown kind": func(m *Envelope) { m.Kind = 2 },
		"zero amount":  func(m *Envelope) { m.Payload = Transfer{From: fill(1)}.Encode() },
		"short":        func(m *Envelope) { m.Payload = m.Payload[:71] },
		"huge":         func(m *Envelope) { m.Payload = make([]byte, MaxPayload+1) },
		"loop":         func(m *Envelope) { m.Dst = m.Origin },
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
	want := map[uint32][3]string{0: {"-", "1", "2"}, 1: {"0", "3", "4"}, 2: {"0", "5", "6"}, 3: {"1", "-", "-"}, 6: {"2", "-", "-"}}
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
	solo := &Layout{Platform: fill(1), Delay: 1, PairMessages: 1, Activation: []uint64{0}, Genesis: genesisIDs(1)}
	for d := range Directions {
		if solo.Edge(5, d).State != Absent {
			t.Fatal("solo shard has an edge")
		}
	}
	two := &Layout{Platform: fill(1), Shard: 1, Delay: 1, PairMessages: 3, Activation: []uint64{0, 0}, Genesis: genesisIDs(2)}
	if e := two.Edge(0, Parent); e.State != Early || e.Neighbor != 0 || e.Limit != 3 {
		t.Fatalf("two-shard edge %+v", e)
	}
	// K=1 and K=30 around the reference window (initial shards: E=0).
	for _, k := range []uint64{1, 30} {
		l := tree7(1, k)
		for _, slot := range []uint64{0, k - 1, k, k + 1} {
			e := l.Edge(slot, Left)
			if slot < k && (e.State != Early || e.Target != 0) || slot >= k && (e.State != Referencing || e.Target != slot-k) {
				t.Fatalf("K=%d slot %d: %+v", k, slot, e)
			}
		}
	}
	// Worst-case limits: edge 1–0 carries 3×4 pairs, edge 3–1 1×6 pairs.
	if l := tree7(1, 30); l.Edge(0, Parent).Limit != 12*16 || l.Edge(0, Left).Limit != 6*16 {
		t.Fatalf("limits %d %d", l.Edge(0, Parent).Limit, l.Edge(0, Left).Limit)
	}
	if _, e := (&Layout{Activation: []uint64{1}}).Slot(^uint64(0)); e == nil {
		t.Fatal("slot overflow accepted")
	}
}

// TestActivationWindow: shard 7 (left child of 3) activates at slot E. The
// edge exists from E, references start at E+K (to slot E: shard 7's genesis
// seen from 3, shard 3's block at E seen from 7), and S2 checks reverse
// references from E+2K. Existing chains keep their binding.
func TestActivationWindow(t *testing.T) {
	const e, k = 50, 30
	act := append(make([]uint64, 7), e)
	old := tree7(3, k)
	grown := &Layout{Platform: old.Platform, Shard: 3, Delay: k, PairMessages: 16, Activation: act, Genesis: genesisIDs(8)}
	child := &Layout{Platform: old.Platform, Shard: 7, Delay: k, PairMessages: 16, Activation: act, Genesis: genesisIDs(8)}
	if !bytes.Equal(old.Binding(), grown.Binding()) {
		t.Fatal("appending a chain changed an existing binding")
	}
	if bytes.Equal(child.Binding(), (&Layout{Platform: old.Platform, Shard: 7, Delay: k, PairMessages: 16, Activation: append(make([]uint64, 7), e+1), Genesis: genesisIDs(8)}).Binding()) {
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
		if c.state != Absent && (down.Neighbor != 7 || up.Neighbor != 3 || down.Start != e || up.Start != e) {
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
	l := tree7(1, 30)
	msgs := []Envelope{envelope(1, 6, 0, 1), envelope(1, 3, 3, 2), envelope(5, 3, 3, 3)}
	outs, e := l.Outputs(100, msgs)
	if e != nil || len(outs[Parent]) != 1 || len(outs[Left]) != 2 || outs[Right] != nil || outs[Left][1].Origin != 5 {
		t.Fatalf("outputs %+v %v", outs, e)
	}
	for name, bad := range map[string]Envelope{
		"not neighbor": envelope(1, 6, 2, 1),
		"platform":     func() Envelope { m := envelope(1, 6, 0, 1); m.Platform[0] = 0; return m }(),
		"kind":         func() Envelope { m := envelope(1, 6, 0, 1); m.Kind = 7; return m }(),
	} {
		if _, e := l.Outputs(100, []Envelope{bad}); e == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Edge 3–1 carries 6 messages per slot with a pair quota of 1: one for
	// each destination. The pair quota is what keeps every edge in budget.
	tight := tree7(3, 30)
	tight.PairMessages = 1
	full := make([]Envelope, 0, 6)
	for dst := range uint32(7) {
		if dst != 3 {
			full = append(full, envelope(3, dst, 1, uint64(dst+1)))
		}
	}
	if outs, e := tight.Outputs(100, full); e != nil || uint64(len(outs[Parent])) != tight.Edge(100, Parent).Limit {
		t.Fatalf("full edge: %v", e)
	}
	if _, e := tight.Outputs(100, append(full, envelope(3, 0, 1, 99))); e == nil || !strings.Contains(e.Error(), "pair 3→0 exceeds 1") {
		t.Fatalf("pair quota: %v", e)
	}
	root := OutRoot(l.Platform, 1, 100, 3, outs[Left])
	if e := VerifyList(l.Platform, 1, 100, 3, root, outs[Left]); e != nil {
		t.Fatal(e)
	}
	empty := OutRoot(l.Platform, 1, 100, 4, nil)
	if e := VerifyList(l.Platform, 1, 100, 4, empty, nil); e != nil {
		t.Fatal("empty list", e)
	}
	left := outs[Left]
	for name, f := range map[string]func() error{
		"drop": func() error { return VerifyList(l.Platform, 1, 100, 3, root, left[:1]) },
		"add": func() error {
			return VerifyList(l.Platform, 1, 100, 3, root, append(append([]Envelope{}, left...), left[0]))
		},
		"reorder":        func() error { return VerifyList(l.Platform, 1, 100, 3, root, []Envelope{left[1], left[0]}) },
		"forged empty":   func() error { return VerifyList(l.Platform, 1, 100, 3, root, nil) },
		"direction":      func() error { return VerifyList(l.Platform, 1, 100, 4, root, left) },
		"slot":           func() error { return VerifyList(l.Platform, 1, 101, 3, root, left) },
		"source":         func() error { return VerifyList(l.Platform, 2, 100, 3, root, left) },
		"platform":       func() error { return VerifyList(fill(0xab), 1, 100, 3, root, left) },
		"empty for full": func() error { return VerifyList(l.Platform, 1, 100, 4, root, nil) },
		"changed amount": func() error {
			m := append([]Envelope{}, left...)
			m[0] = envelope(1, 3, 3, 9)
			return VerifyList(l.Platform, 1, 100, 3, root, m)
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
		"self":       func(l *Layout) { l.Shard = 7 },
		"genesis":    func(l *Layout) { l.Genesis = l.Genesis[:6] },
		"short id":   func(l *Layout) { l.Genesis[3] = "short" },
		"activation": func(l *Layout) { l.Activation = l.Activation[:1] },
	} {
		l := tree7(1, 30)
		change(l)
		if l.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	base := tree7(1, 30)
	for name, change := range map[string]func(*Layout){
		"platform": func(l *Layout) { l.Platform[0] = 1 },
		"shard":    func(l *Layout) { l.Shard = 2 },
		"delay":    func(l *Layout) { l.Delay = 1 },
		"pairs":    func(l *Layout) { l.PairMessages = 2 },
	} {
		l := tree7(1, 30)
		change(l)
		if bytes.Equal(l.Binding(), base.Binding()) {
			t.Errorf("%s did not change the binding", name)
		}
	}
	l := tree7(1, 30)
	l.Genesis[0] = core.ID(string(bytes.Repeat([]byte{9}, 32)))
	l.Activation[5] = 9 // another shard's activation
	if !bytes.Equal(l.Binding(), base.Binding()) {
		t.Fatal("genesis IDs and other activations must stay out of the binding")
	}
}

const (
	oneMessageVector = "23b180517b980907e0a80f4c2a4d14e5a5e58afbbda333512f699841d1f61575"
	emptyListVector  = "e5a6c440a2285db1b50374d53d736825b112c42dc04ae7310e5942346848d2ea"
)
