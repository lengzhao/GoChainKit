package shard

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestPathAndHops(t *testing.T) {
	for _, c := range []struct {
		src, dst uint32
		want     string
	}{
		{3, 6, "[3 1 0 2 6]"},
		{6, 3, "[6 2 0 1 3]"},
		{0, 6, "[0 2 6]"},
		{4, 3, "[4 1 3]"},
		{5, 5, "[5]"},
	} {
		if got := fmt.Sprint(Path(c.src, c.dst)); got != c.want {
			t.Errorf("Path(%d,%d)=%s, want %s", c.src, c.dst, got, c.want)
		}
	}
	// Every hop of every path is NextHop of the previous one.
	for src := range uint32(15) {
		for dst := range uint32(15) {
			p := Path(src, dst)
			for i := 0; i+1 < len(p); i++ {
				if NextHop(p[i], dst) != p[i+1] {
					t.Fatalf("Path(%d,%d)=%v disagrees with NextHop at %d", src, dst, p, p[i])
				}
			}
		}
	}
	l := tree7(3, 30)
	hops, e := l.Hops(3, 6, 100)
	if e != nil || fmt.Sprint(hops) != "[{3 100} {1 130} {0 160} {2 190} {6 220}]" {
		t.Fatalf("hops %v %v", hops, e)
	}
	if _, e := l.Hops(3, 6, ^uint64(0)-50); e == nil {
		t.Fatal("overflowing schedule accepted")
	}
}

func TestRouteAndQuota(t *testing.T) {
	l := tree7(3, 30)
	pay := Transfer{From: fill(1), To: fill(1), Amount: 5}.Encode()
	m, e := l.Route(100, KindTransfer, fill(9), 6, pay)
	if e != nil || m.Origin != 3 || m.Dst != 6 || m.NextHop != 1 || m.OriginTx != fill(9) {
		t.Fatalf("route %+v %v", m, e)
	}
	for name, f := range map[string]func() error{
		"self":         func() error { _, e := l.Route(100, KindTransfer, fill(9), 3, pay); return e },
		"unknown kind": func() error { _, e := l.Route(100, 9, fill(9), 6, pay); return e },
		"no such shard": func() error {
			_, e := l.Route(100, KindTransfer, fill(9), 7, pay)
			return e
		},
	} {
		if f() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Shard 6 activates at slot 500: unreachable before.
	late := tree7(3, 30)
	late.Activation[6] = 500
	if _, e := late.Route(499, KindTransfer, fill(9), 6, pay); e == nil {
		t.Fatal("inactive destination accepted")
	}
	if _, e := late.Route(500, KindTransfer, fill(9), 6, pay); e != nil {
		t.Fatal(e)
	}

	q := l.Quota()
	for range l.PairMessages {
		if e := q.Reserve(6); e != nil {
			t.Fatal(e)
		}
	}
	if e := q.Reserve(6); !errors.Is(e, ErrQuota) {
		t.Fatalf("over quota: %v", e)
	}
	if e := q.Reserve(5); e != nil {
		t.Fatal("quotas are per destination", e)
	}
	q.Release(6)
	if e := q.Reserve(6); e != nil {
		t.Fatal("released slot not reusable", e)
	}
}

func TestInboundRejects(t *testing.T) {
	l := tree7(1, 30) // parent 0, children 3 and 4
	const slot = 130
	var fromLeft, fromParent [Directions][]Envelope
	fromLeft[Left] = []Envelope{envelope(3, 6, 1, 1), envelope(3, 1, 1, 2)}
	fromParent[Parent] = []Envelope{envelope(6, 3, 1, 3)}
	in, e := l.Inbound(slot, fromLeft, nil)
	if e != nil || len(in.Credits) != 1 || in.Credits[0].Dst != 1 || len(in.Forwards) != 1 {
		t.Fatalf("inbound %+v %v", in, e)
	}
	f := in.Forwards[0]
	want := fromLeft[Left][0]
	want.NextHop = 0
	if f.NextHop != 0 || string(f.Encode()) != string(want.Encode()) {
		t.Fatal("forward changed more than the next hop")
	}
	if in, e := l.Inbound(slot, fromParent, nil); e != nil || in.Forwards[0].NextHop != 3 {
		t.Fatalf("downward forward %v", e)
	}

	list := func(d int, ms ...Envelope) (out [Directions][]Envelope) { out[d] = ms; return }
	over := make([]Envelope, 17)
	for i := range over {
		over[i] = envelope(3, 6, 1, uint64(i+1))
	}
	cases := map[string]struct {
		slot  uint64
		lists [Directions][]Envelope
		seen  Seen
		want  string
	}{
		"detour":       {slot, list(Left, envelope(4, 0, 1, 1)), nil, "off its route"},
		"send back":    {slot, list(Parent, envelope(3, 6, 1, 1)), nil, "off its route"},
		"wrong field":  {slot, list(Left, envelope(3, 6, 4, 1)), nil, "off its route"},
		"unknown kind": {slot, list(Left, func() Envelope { m := envelope(3, 6, 1, 1); m.Kind = 2; return m }()), nil, "kind 2 unknown"},
		"platform":     {slot, list(Left, func() Envelope { m := envelope(3, 6, 1, 1); m.Platform[0] = 1; return m }()), nil, "platform"},
		"duplicate":    {slot, list(Left, envelope(3, 6, 1, 1), envelope(3, 0, 1, 1)), nil, "duplicate"},
		"over quota":   {slot, list(Left, over...), nil, "exceeds 16"},
		"early edge":   {10, list(Left, envelope(3, 6, 1, 1)), nil, "without a reference"},
		"seen": {slot, list(Left, envelope(3, 6, 1, 1)), func(uint32, [HashSize]byte) (bool, error) { return true, nil },
			"already processed"},
	}
	for name, c := range cases {
		if _, e := l.Inbound(c.slot, c.lists, c.seen); e == nil || !strings.Contains(e.Error(), c.want) {
			t.Errorf("%s: %v", name, e)
		}
	}
	// Missing history is a wait, never a rejection.
	_, e = l.Inbound(slot, fromLeft, func(uint32, [HashSize]byte) (bool, error) { return false, ErrUnavailable })
	if !errors.Is(e, ErrUnavailable) {
		t.Fatalf("unavailable history: %v", e)
	}
	// Outputs refuses detours too: shard 1 cannot send 3's message to 6 via 3.
	if _, e := l.Outputs(slot, []Envelope{envelope(3, 6, 3, 1)}); e == nil || !strings.Contains(e.Error(), "off its route") {
		t.Fatalf("outputs detour: %v", e)
	}
}

// net simulates every shard of a binary tree in global-slot lockstep using
// only the routing layer: the origin debits amount plus fee, intermediates
// forward, the destination credits. It tracks the D12 supply equation.
type net struct {
	t       *testing.T
	layouts []*Layout
	fee     uint64
	outs    map[Hop][Directions][]Envelope
	bal     []map[[32]byte]uint64
	in, out []uint64 // cumulative transfers in and out per shard
	burned  uint64
	genesis uint64
	seen    []map[[HashSize]byte]bool // per shard, by origin tx (origins are unique tx IDs here)
	pending [][]order                 // per origin shard, waiting for quota
	hops    map[[HashSize]byte][]Hop  // observed processing per message
	inbound []uint64                  // largest inbound list per shard
	local   []int                     // local transactions per shard
	nextTx  uint64
}

type order struct {
	dst      uint32
	from, to [32]byte
	amount   uint64
}

func newNet(t *testing.T, n int, k, pairs uint64, fund map[[32]byte]uint64) *net {
	w := &net{t: t, fee: 1, outs: map[Hop][Directions][]Envelope{}, hops: map[[HashSize]byte][]Hop{}}
	for i := range n {
		l := &Layout{Platform: fill(0xaa), Shard: uint32(i), Delay: k, PairMessages: pairs, Activation: make([]uint64, n), Genesis: genesisIDs(n)}
		w.layouts = append(w.layouts, l)
		b := map[[32]byte]uint64{}
		for a, v := range fund {
			b[a] = v
			w.genesis += v
		}
		w.bal = append(w.bal, b)
		w.seen = append(w.seen, map[[HashSize]byte]bool{})
	}
	w.in, w.out, w.pending = make([]uint64, n), make([]uint64, n), make([][]order, n)
	w.inbound, w.local = make([]uint64, n), make([]int, n)
	return w
}

func (w *net) step(slot uint64) {
	for s, l := range w.layouts {
		var lists [Directions][]Envelope
		var total uint64
		for d := range Directions {
			e := l.Edge(slot, d)
			if e.State != Referencing {
				continue
			}
			nb := w.layouts[e.Neighbor]
			for dd := range Directions {
				if ne := nb.Edge(e.Target, dd); ne.State != Absent && ne.Neighbor == l.Shard {
					msgs := w.outs[Hop{e.Neighbor, e.Target}][dd]
					root := OutRoot(l.Platform, e.Neighbor, e.Target, l.Shard, msgs)
					if err := VerifyList(l.Platform, e.Neighbor, e.Target, l.Shard, root, msgs); err != nil {
						w.t.Fatal(err)
					}
					if uint64(len(msgs)) > ne.Limit {
						w.t.Fatalf("edge %d→%d slot %d carries %d > limit %d", e.Neighbor, l.Shard, e.Target, len(msgs), ne.Limit)
					}
					lists[d] = msgs
					total += uint64(len(msgs))
				}
			}
		}
		w.inbound[s] = max(w.inbound[s], total)
		seen := func(_ uint32, tx [HashSize]byte) (bool, error) { return w.seen[s][tx], nil }
		in, err := l.Inbound(slot, lists, seen)
		if err != nil {
			w.t.Fatalf("shard %d slot %d: %v", s, slot, err)
		}
		for _, m := range in.Credits {
			tr, _ := DecodeTransfer(m.Payload)
			w.bal[s][tr.To] += tr.Amount
			w.in[s] += tr.Amount
			w.mark(s, slot, m)
		}
		for _, m := range in.Forwards {
			tr, _ := DecodeTransfer(m.Payload)
			w.in[s] += tr.Amount
			w.out[s] += tr.Amount
			w.mark(s, slot, m)
		}
		emit := in.Forwards
		q, rest := l.Quota(), w.pending[s][:0:0]
		for _, o := range w.pending[s] {
			if q.Reserve(o.dst) != nil {
				rest = append(rest, o)
				continue
			}
			w.nextTx++
			var tx [HashSize]byte
			copy(tx[:], fmt.Appendf(nil, "%d", w.nextTx))
			m, err := l.Route(slot, KindTransfer, tx, o.dst, Transfer{From: o.from, To: o.to, Amount: o.amount}.Encode())
			if err != nil {
				w.t.Fatal(err)
			}
			if w.bal[s][o.from] < o.amount+w.fee {
				w.t.Fatalf("shard %d: insufficient funds", s)
			}
			w.bal[s][o.from] -= o.amount + w.fee
			w.burned += w.fee
			w.out[s] += o.amount
			w.local[s]++
			w.mark(s, slot, m)
			emit = append(emit, m)
		}
		w.pending[s] = rest
		outs, err := l.Outputs(slot, emit)
		if err != nil {
			w.t.Fatalf("shard %d slot %d outputs: %v", s, slot, err)
		}
		w.outs[Hop{uint32(s), slot}] = outs
	}
	w.conserved(slot)
}

func (w *net) mark(s int, slot uint64, m Envelope) {
	w.seen[s][m.OriginTx] = true
	w.hops[m.OriginTx] = append(w.hops[m.OriginTx], Hop{uint32(s), slot})
}

// conserved checks Σbalances + burned + Σout − Σin = genesis.
func (w *net) conserved(slot uint64) {
	sum := w.burned
	for s := range w.layouts {
		for _, v := range w.bal[s] {
			sum += v
		}
		sum += w.out[s] - w.in[s]
	}
	if sum != w.genesis {
		w.t.Fatalf("slot %d: supply %d, genesis %d", slot, sum, w.genesis)
	}
}

// TestFourHopTransfer: the documented 3@100 → 1@130 → 0@160 → 2@190 → 6@220
// transfer between the same address on both chains, K=30. Intermediate
// blocks are empty (no local transactions) and still forward.
func TestFourHopTransfer(t *testing.T) {
	alice := fill(0x11)
	w := newNet(t, 7, 30, 16, map[[32]byte]uint64{alice: 1000})
	for slot := uint64(0); slot <= 260; slot++ {
		if slot == 100 {
			w.pending[3] = append(w.pending[3], order{dst: 6, from: alice, to: alice, amount: 100})
		}
		w.step(slot)
		for _, s := range []int{0, 1, 2, 4, 5} {
			if w.bal[s][alice] != 1000 {
				t.Fatalf("slot %d: intermediate/bystander shard %d balance %d", slot, s, w.bal[s][alice])
			}
		}
		if want := uint64(1000); slot >= 220 {
			want = 1100
			if w.bal[6][alice] != want {
				t.Fatalf("slot %d: destination balance %d", slot, w.bal[6][alice])
			}
		} else if w.bal[6][alice] != want {
			t.Fatalf("slot %d: credited early (%d)", slot, w.bal[6][alice])
		}
		if slot >= 100 && w.bal[3][alice] != 1000-101 {
			t.Fatalf("slot %d: origin balance %d, debited once is %d", slot, w.bal[3][alice], 1000-101)
		}
	}
	if len(w.hops) != 1 {
		t.Fatalf("messages %d", len(w.hops))
	}
	want, _ := w.layouts[3].Hops(3, 6, 100)
	for _, got := range w.hops {
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("observed hops %v, schedule %v", got, want)
		}
	}
	for _, s := range []int{0, 1, 2, 6} {
		if w.local[s] != 0 {
			t.Fatalf("shard %d had local transactions", s)
		}
	}
	if w.in[1] != 100 || w.out[1] != 100 || w.in[6] != 100 || w.out[3] != 100 {
		t.Fatalf("transfer counters in %v out %v", w.in, w.out)
	}
}

// TestHotspotLoad: every shard tries to send PairMessages+2 transfers to every
// other shard in every slot for longer than 2K slots, so one-hop and two-hop
// flows reach the root in the same slot (steady state). The origin quota defers the excess, no
// edge list exceeds its limit, the root sees exactly the worst-case inbound
// load s×(N−s)×q per child edge, and every transfer lands once.
func TestHotspotLoad(t *testing.T) {
	const n, k, q = 7, 30, 16
	a := fill(0x22)
	w := newNet(t, n, k, q, map[[32]byte]uint64{a: 1 << 40})
	orders := 0
	const load = 2*k + 10
	for slot := uint64(0); slot < load+4*k+20; slot++ {
		if slot < load {
			for s := range n {
				for dst := range uint32(n) {
					if dst == uint32(s) {
						continue
					}
					for range q + 2 {
						w.pending[s] = append(w.pending[s], order{dst: dst, from: a, to: a, amount: 1})
						orders++
					}
				}
			}
		}
		w.step(slot)
	}
	for s := range n {
		if len(w.pending[s]) != 0 {
			t.Fatalf("shard %d still has %d deferred orders", s, len(w.pending[s]))
		}
	}
	if len(w.hops) != orders {
		t.Fatalf("emitted %d of %d orders", len(w.hops), orders)
	}
	for tx, h := range w.hops {
		last := h[len(h)-1]
		first := h[0]
		want, _ := w.layouts[first.Shard].Hops(first.Shard, last.Shard, first.Slot)
		if fmt.Sprint(h) != fmt.Sprint(want) {
			t.Fatalf("message %x hops %v, schedule %v", tx[:4], h, want)
		}
	}
	// Root inbound: both child edges at their limit 3×4×16 = 192.
	root := w.layouts[0]
	if worst := root.Edge(k, Left).Limit + root.Edge(k, Right).Limit; w.inbound[0] != worst || worst != 384 {
		t.Fatalf("root inbound %d, worst case %d", w.inbound[0], worst)
	}
	// All transfers completed: in-flight is zero, so Σout = Σin over the
	// platform and only fees left the balances.
	var in, out uint64
	for s := range n {
		in += w.in[s]
		out += w.out[s]
	}
	if in != out {
		t.Fatalf("in-flight %d after drain", out-in)
	}
}

// TestRouteActivation: hops are checked against the activation table at the
// origin slot derived from the hop's position, inbound and outbound alike.
func TestRouteActivation(t *testing.T) {
	list := func(d int, ms ...Envelope) (out [Directions][]Envelope) { out[d] = ms; return }
	l := tree7(1, 30) // N=7: shards 0..6
	for name, c := range map[string]struct {
		slot  uint64
		lists [Directions][]Envelope
		want  string
	}{
		// Path 7→3→1 is a valid tree path, but shard 7 does not exist.
		"missing origin": {130, list(Left, envelope(7, 1, 1, 1)), "not active at origin slot 70"},
		// Path 2→0→1→3→7: shard 1 would forward to a shard that does not exist.
		"missing destination": {130, list(Parent, envelope(2, 7, 1, 1)), "not active at origin slot 70"},
		// Shard 1 at 40 reads parent slot 10; 6 sits two hops before 0, so the
		// origin slot would be 10−60.
		"slot underflow": {40, list(Parent, envelope(6, 1, 1, 1)), "predates"},
	} {
		if _, e := l.Inbound(c.slot, c.lists, nil); e == nil || !strings.Contains(e.Error(), c.want) {
			t.Errorf("%s: %v", name, e)
		}
	}
	if _, e := l.Outputs(130, []Envelope{envelope(2, 7, 3, 1)}); e == nil || !strings.Contains(e.Error(), "not active at origin slot 70") {
		t.Error("outputs forwarded toward a missing shard")
	}
	if _, e := l.Outputs(130, []Envelope{envelope(7, 0, 0, 1)}); e == nil || !strings.Contains(e.Error(), "not active at origin slot 70") {
		t.Error("outputs forwarded from a missing shard")
	}
	if _, e := tree7(0, 30).Outputs(30, []Envelope{envelope(6, 1, 1, 1)}); e == nil || !strings.Contains(e.Error(), "predates") {
		t.Error("outputs accepted a forward older than the origin's first slot")
	}

	// Shard 3 activates at 150, in flight for a transfer 6@100 → 3@220
	// (6→2→0→1→3): shard 1 must not forward it at 190, inbound or outbound.
	late := tree7(1, 30)
	late.Activation[3] = 150
	msg := envelope(6, 3, 1, 1)
	if _, e := late.Inbound(190, list(Parent, msg), nil); e == nil || !strings.Contains(e.Error(), "origin slot 100") {
		t.Fatalf("in-flight activation inbound: %v", e)
	}
	fwd := msg
	fwd.NextHop = 3
	if _, e := late.Outputs(190, []Envelope{fwd}); e == nil || !strings.Contains(e.Error(), "origin slot 100") {
		t.Fatal("in-flight activation outbound accepted")
	}
	// The same transfer sent at 150 or later is fine at every hop.
	in, e := late.Inbound(240, list(Parent, msg), nil)
	if e != nil || len(in.Forwards) != 1 {
		t.Fatalf("transfer after activation: %v", e)
	}
	if _, e := late.Outputs(240, in.Forwards); e != nil {
		t.Fatal(e)
	}
	src := tree7(6, 30)
	src.Activation[3] = 150
	if _, e := src.Route(149, KindTransfer, fill(9), 3, msg.Payload); e == nil {
		t.Fatal("route to a shard before it activates")
	}
	if _, e := src.Route(150, KindTransfer, fill(9), 3, msg.Payload); e != nil {
		t.Fatal(e)
	}
}

// TestFourHopTransferLateLeaf: the regular four-hop transfer still works on a
// tree where an unrelated leaf (5) activates mid-flight.
func TestFourHopTransferLateLeaf(t *testing.T) {
	a := fill(0x33)
	w := newNet(t, 7, 30, 16, map[[32]byte]uint64{a: 1000})
	for _, l := range w.layouts {
		l.Activation[5] = 150
	}
	for slot := uint64(0); slot <= 230; slot++ {
		if slot == 100 {
			w.pending[3] = append(w.pending[3], order{dst: 6, from: a, to: a, amount: 100})
		}
		w.step(slot)
	}
	if w.bal[6][a] != 1100 || w.bal[3][a] != 899 || w.bal[0][a] != 1000 {
		t.Fatalf("balances 3=%d 0=%d 6=%d", w.bal[3][a], w.bal[0][a], w.bal[6][a])
	}
}
