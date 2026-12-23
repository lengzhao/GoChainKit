// Package c1sim models one checkpoint (ordinal zero) after its production deadline.
package c1sim

import "math/bits"

const (
	members = 21
	quorum  = 15
	propose = 0
	pre     = 1
	commit  = 2
)

// A nonempty value is the exact history ID in this model. Bits encode normal
// slots of an already validated 23-slot history. Zero is reserved for nil.
type value uint32

const placeholder value = 1 << 23

func (v value) score() int { return bits.OnesCount32(uint32(v & (placeholder - 1))) }

type slot struct{ round, step int }
type vote struct {
	slot
	from int
	v    value
}
type proof struct {
	round int
	v     value
}

// One participant per identity, one signature per value even after equivocation.
type ballots map[int]map[value]bool

type node struct {
	id int
	slot
	proposal, best        value
	data                  map[value]bool
	received              map[slot]ballots
	signed                []vote
	lock, valid, decision proof
	installed             bool
}

func newNode(id int) *node {
	return &node{id: id, data: map[value]bool{}, received: map[slot]ballots{}, lock: proof{-1, 0}, valid: proof{-1, 0}}
}
func (n *node) learn(v value) {
	if v < placeholder || v >= 2*placeholder {
		return
	}
	n.data[v] = true
	if n.best == 0 || v.score() > n.best.score() {
		n.best = v
	}
	n.installed = n.decision.v != 0 && n.data[n.decision.v]
}
func (n *node) leaderValue() value {
	if n.valid.v != 0 && n.data[n.valid.v] {
		return n.valid.v
	}
	return n.best
}
func (n *node) enter(r int) {
	if r > n.round && n.decision.v == 0 {
		n.slot = slot{r, propose}
		n.proposal = 0
	}
}
func (n *node) sign(s slot, v value) vote {
	if n.decision.v != 0 || s != n.slot || v != 0 && !n.data[v] || s.step == propose && n.id != s.round%members {
		panic("illegal signature")
	}
	m := vote{s, n.id, v}
	n.signed = append(n.signed, m)
	n.step++
	return m
}

// The proposer signs once. Proposal delivery is independent of body delivery.
func (n *node) offer() vote {
	v := n.leaderValue()
	if v == 0 {
		panic("no proposal")
	}
	n.proposal = v
	return n.sign(slot{n.round, propose}, v)
}
func (n *node) prevote(m vote) vote {
	if m.slot == (slot{n.round, propose}) && m.from == n.round%members {
		n.proposal = m.v
	}
	if n.step == propose {
		n.step = pre
	}
	v := n.lock.v
	if v == 0 && n.data[n.proposal] {
		v = n.proposal
		if n.best.score() > v.score() && !n.prior(v) {
			v = 0
		}
	}
	return n.sign(slot{n.round, pre}, v)
}
func (n *node) prior(v value) bool {
	for s, row := range n.received {
		if s.step == pre && s.round < n.round && count(row, v) >= quorum {
			return true
		}
	}
	return false
}
func count(row ballots, v value) int {
	total := 0
	for _, x := range row {
		if x[v] {
			total++
		}
	}
	return total
}
func (n *node) receive(m vote) {
	if m.from < 0 || m.from >= members || m.round < 0 || m.step != pre && m.step != commit {
		return
	}
	row := n.received[m.slot]
	if row == nil {
		row = ballots{}
		n.received[m.slot] = row
	}
	if row[m.from][m.v] {
		return
	}
	if row[m.from] == nil {
		row[m.from] = map[value]bool{}
	}
	row[m.from][m.v] = true
	if len(row) < quorum {
		return
	}
	n.enter(m.round)
	if m.round == n.round && m.step == commit && n.step <= commit {
		n.step = commit + 1
	}
	if count(row, m.v) != quorum {
		return
	}
	p := proof{m.round, m.v}
	if m.step == commit {
		if m.v == 0 {
			return
		}
		if n.decision.v != 0 && n.decision.v != m.v {
			panic("conflicting certificates")
		}
		if n.decision.v == 0 {
			n.decision = p
			n.installed = n.data[m.v]
		}
		return
	}
	if m.v != 0 && m.round > n.valid.round {
		n.valid = p
	}
	if m.round > n.lock.round && m.v != n.lock.v {
		n.lock = proof{-1, 0}
	}
	if m.round == n.round && n.step > commit && n.data[m.v] && (n.proposal == m.v || n.lock.v == m.v) {
		n.lock = p
	}
}

// Called on POL or expiry of the prevote wait after quorum participation.
func (n *node) precommit() vote {
	row := n.received[slot{n.round, pre}]
	if len(row) < quorum {
		panic("premature timeout")
	}
	var v value
	for _, x := range []value{n.lock.v, n.proposal} {
		if n.data[x] && count(row, x) >= quorum {
			v = x
			n.lock = proof{n.round, v}
			break
		}
	}
	return n.sign(slot{n.round, commit}, v)
}
func (n *node) expire() {
	if len(n.received[slot{n.round, commit}]) >= quorum {
		n.enter(n.round + 1)
	}
}
