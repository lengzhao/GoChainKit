package c1sim

import (
	"maps"
	"slices"
	"testing"
)

const (
	full = 2*placeholder - 1
	a    = full - 1
	b    = full - 2
)

type group []*node

func cluster() group {
	g := make(group, members)
	for i := range g {
		g[i] = newNode(i)
	}
	return g
}
func (g group) learn(v value) {
	for _, n := range g {
		n.learn(v)
	}
}
func (g group) deliver(ms []vote) {
	for _, m := range ms {
		for _, n := range g {
			n.receive(m)
		}
	}
}
func (g group) poll(m vote) []vote {
	var out []vote
	for _, n := range g {
		out = append(out, n.prevote(m))
	}
	return out
}
func (g group) finish() []vote {
	var out []vote
	for _, n := range g {
		out = append(out, n.precommit())
	}
	return out
}
func (g group) advance() {
	for _, n := range g {
		n.expire()
	}
}
func (g group) check(t *testing.T, want value) {
	t.Helper()
	for _, n := range g {
		if n.decision.v != want || n.installed != (want != 0) {
			t.Fatalf("id=%d round=%d decision=%v installed=%v want=%x", n.id, n.round, n.decision, n.installed, want)
		}
		last := -1
		for _, m := range n.signed {
			pos := 3*m.round + m.step
			if pos <= last {
				t.Fatalf("backsign %+v", m)
			}
			last = pos
		}
	}
	t.Logf("nodes=%d round=%d decision=%x score=%d", len(g), g[0].round, want, want.score())
}
func (g group) settle(t *testing.T, v value) {
	m := g[g[0].round%members].offer()
	if m.v != v {
		t.Fatal("unexpected proposal", m)
	}
	g.deliver(g.poll(m))
	g.deliver(g.finish())
	g.check(t, v)
}
func TestScores(t *testing.T) {
	for _, tc := range []struct {
		name        string
		base, other value
		holders     int
	}{
		{"seven", a, full, 7}, {"six", a, full, 6}, {"interleaved", a, b, 10}, {"placeholder", placeholder, placeholder, 21},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := cluster()
			g[members-tc.holders:].learn(tc.other)
			g.learn(tc.base)
			p := g.poll(g[0].offer())
			for i, m := range p {
				reject := i >= members-tc.holders && tc.other.score() > tc.base.score()
				if (m.v == 0) != reject {
					t.Fatal(m)
				}
			}
			g.deliver(p)
			g.deliver(g.finish())
			if tc.holders == 7 {
				g.check(t, 0)
				g.advance()
				g.learn(full)
				g.settle(t, full)
			} else {
				g.check(t, tc.base)
			}
		})
	}
}
func TestPartition(t *testing.T) {
	g := cluster()
	g.learn(a)
	p := g.poll(g[0].offer())
	g[:11].deliver(p[:11])
	g[11:].deliver(p[11:])
	g.advance()
	for _, n := range g {
		if n.round != 0 || len(n.received[slot{0, pre}]) > 11 {
			t.Fatal(n.id)
		}
	}
	g.check(t, 0)
	g.deliver(p)
	g.deliver(g.finish())
	g.check(t, a)
}
func TestSilentSixMixed(t *testing.T) {
	g := cluster()[:15]
	g.learn(a)
	g[14].learn(full)
	p := g.poll(g[0].offer())
	g.deliver(p)
	c := g.finish()
	g[:7].deliver(c)
	g[7:].deliver(c[:14])
	g.check(t, 0)
	g.advance()
	g.learn(full)
	m := g[1].offer()
	early := g[:7].poll(m)
	g[7:].deliver(early)
	for _, n := range g[7:] {
		if n.round != 0 {
			t.Fatal("advanced without quorum", n.id)
		}
	}
	if g[1].round != 1 {
		t.Fatal("seven skipped")
	}
	g[7:].deliver(c[14:])
	g[7:].advance()
	g.deliver(append(early, g[7:].poll(m)...))
	g.deliver(g.finish())
	g.check(t, full)
}
func faults(r, s int, v value) []vote {
	var ms []vote
	for i := 15; i < 21; i++ {
		ms = append(ms, vote{slot{r, s}, i, v})
	}
	return ms
}
func TestDelayedNinePlusSix(t *testing.T) {
	g := cluster()[:15]
	g[:9].learn(a)
	p := g.poll(g[0].offer())
	g.deliver(p)
	g.learn(full)
	g[:9].deliver(faults(0, pre, a))
	c := g.finish()
	for i, m := range c {
		if (m.v == a) != (i < 9) {
			t.Fatal(m)
		}
	}
	g[9:].deliver(faults(0, pre, a))
	g.deliver(c)
	g.check(t, 0)
	g.advance()
	g.learn(a)
	g.settle(t, a)
}
func TestDifferentLocks(t *testing.T) {
	g := cluster()[:15]
	g[1].learn(b)
	g.learn(a)
	g.learn(b)
	p := g.poll(g[0].offer())
	g[9:].deliver(p)
	g[:9].deliver(p[:9])
	g[:9].deliver(faults(0, pre, 0))
	g.deliver(g.finish())
	g.advance()
	p = g.poll(g[1].offer())
	g.deliver(p)
	g[:9].deliver(faults(1, pre, b))
	g.deliver(g.finish())
	g.advance()
	if g[0].lock != (proof{1, b}) || g[9].lock != (proof{0, a}) {
		t.Fatal("expected distinct locks")
	}
	g[9:].deliver(faults(1, pre, b))
	if g[9].lock.v != 0 {
		t.Fatal("old lock retained")
	}
	g.settle(t, b)
}
func restart(n *node) *node {
	r := *n
	r.signed = slices.Clone(n.signed)
	r.data = maps.Clone(n.data)
	r.received = maps.Clone(n.received)
	for s, row := range r.received {
		r.received[s] = maps.Clone(row)
		for id, votes := range row {
			r.received[s][id] = maps.Clone(votes)
		}
	}
	return &r
}
func TestOldDecision(t *testing.T) {
	g := cluster()[:15]
	g.learn(a)
	g.deliver(g.poll(g[0].offer()))
	c := append(g.finish()[:14], vote{slot{0, commit}, 15, a})
	g.deliver(c[:14])
	g.deliver([]vote{{slot{0, commit}, 16, 0}})
	g[:1].deliver(c[14:])
	g.advance()
	g[:1].check(t, a)
	g[1:].check(t, 0)
	g[1:].deliver(c)
	g.check(t, a)
	if g[1].round != 1 || g[1].decision.round != 0 {
		t.Fatal("rollback")
	}
	n := newNode(20)
	group{n}.deliver(c)
	if n.installed || n.decision.v != a {
		t.Fatal("missing body")
	}
	n.learn(a)
	if !n.installed {
		t.Fatal("install")
	}
}
func TestLatePOL(t *testing.T) {
	g := cluster()[:15]
	g.learn(a)
	p := g.poll(g[0].offer())
	g.deliver(p[:9])
	g.deliver(faults(0, pre, 0))
	c := g.finish()
	g.deliver(p)
	for i, n := range g {
		if c[i].v != 0 || n.lock.v != a || n.signed[len(n.signed)-1] != c[i] {
			t.Fatal(i)
		}
	}
	g.deliver(c)
	g.advance()
	g.learn(full)
	g.settle(t, a)
}
func rejected(t *testing.T, n *node, s slot) {
	t.Helper()
	before := len(n.signed)
	defer func() {
		if recover() == nil || len(n.signed) != before {
			t.Fatal("signed", s)
		}
	}()
	n.sign(s, 0)
}
func TestRestartHoles(t *testing.T) {
	g := cluster()
	g.learn(full)
	for range 3 {
		active := g[:15]
		active.deliver(active.poll(vote{}))
		active.deliver(active.finish())
		active.advance()
	}
	p := g[:15].poll(vote{})
	g[:15].deliver(p)
	c := g[:15].finish()
	n := g[20]
	one := group{n}
	one.deliver(p[:8])
	one.deliver(c[:7])
	one.deliver(p[:8])
	if n.round != 0 {
		t.Fatal("mixed stages or duplicates")
	}
	one.deliver(c)
	n = restart(n)
	if n.round != 3 || n.best != full || n.decision.v != 0 || n.step != commit+1 {
		t.Fatal("restart")
	}
	rejected(t, n, slot{2, commit})
	rejected(t, n, slot{3, pre})
	rejected(t, n, slot{3, commit})
	n.expire()
	group{g[4]}.deliver(c)
	g[4].expire()
	if g[4].round != 4 {
		t.Fatal("leader did not advance")
	}
	if m := n.prevote(g[4].offer()); m.round != 4 || m.v != full {
		t.Fatal(m)
	}
}

func TestEquivocationBeforeOldCertificate(t *testing.T) {
	n := newNode(1)
	s := slot{0, commit}
	n.receive(vote{s, 15, 0})
	for i := 0; i < 13; i++ {
		n.receive(vote{s, i, a})
	}
	n.receive(vote{s, 15, a})
	n.receive(vote{s, 15, a})
	n.expire()
	if n.round != 0 || n.decision.v != 0 {
		t.Fatal("duplicate participation")
	}
	n.receive(vote{s, 16, 0})
	n.expire()
	if n.slot != (slot{1, propose}) || n.decision.v != 0 {
		t.Fatal("duplicate certificate signer")
	}
	for i := 0; i < 14; i++ {
		n.receive(vote{s, i, a})
	}
	n.receive(vote{s, 15, a})
	if n.decision != (proof{0, a}) || n.slot != (slot{1, propose}) || n.installed {
		t.Fatal("old certificate lost or watermark changed", n.decision, n.slot)
	}
	rejected(t, n, n.slot)
	n.learn(a)
	if !n.installed {
		t.Fatal("missing installation")
	}
	rejected(t, n, n.slot)
}

// Charge each attempt the design example's eight slots, not measured time.
func TestRestartDisclosure(t *testing.T) {
	g := cluster()[:15]
	g.learn(placeholder)
	for r := 0; r < 4; r++ {
		v := placeholder | value((1<<(r+1))-1)
		g[14].learn(v)
		g[14] = restart(g[14])
		holder := g[14]
		if holder.best != v || !holder.data[v] {
			t.Fatal("lost branch", r)
		}
		p := g.poll(g[r].offer())
		if p[14].v != 0 || holder.round != r {
			t.Fatal("missing veto", r)
		}
		g.deliver(p)
		g.deliver(g.finish())
		g.check(t, 0)
		g.advance()
		g[:14].learn(holder.best)
	}
	g.settle(t, placeholder|15)
	attempts := g[0].round + 1
	slots := 23 + 2 + 1 + 8*attempts + 3
	t.Logf("round changes=%d attempts=%d estimated slots=%d K=60", attempts-1, attempts, slots)
	if attempts != 5 || slots <= 60 {
		t.Fatal("expected budget overrun")
	}
}
