"""Root-shard finality candidate "5 distinct signers in the last 7 slots".

Run: python3 docs/sharding/root_window_model.py [--fuzz N] [--seed S]

Fixed committee of 7 rotating producers (slot s is produced by s % 7), at most
2 Byzantine.  Empty slots are deterministic placeholders without signatures.

Part A replays concrete slot-level traces against the single-window candidate
and the lock variants discussed in the 2026-12-16 architecture note.
Part B checks the revision: block signatures as FFG votes on aligned 7-slot
windows (justify with 5/7, finalize with two consecutive justified windows).
Part C is a bounded exhaustive window-level search of the revision, including
restart without the signing record and committee hand-over.
"""
import random
import sys
from functools import lru_cache
from itertools import combinations, combinations_with_replacement, product

N, Q, W = 7, 5, 7          # members, quorum, window length in slots
G = "G"                    # genesis block id, slot -1


# --------------------------------------------------------------------------
# Slot-level block tree shared by parts A and B.

class Tree:
    def __init__(self):
        self.slot = {G: -1}
        self.parent = {G: None}
        self.signer = {G: None}
        self.source = {G: None}    # FFG source checkpoint (epoch, block)
        self.anc = {G: frozenset([G])}
        self.order = [G]

    def add(self, bid, slot, parent, signer, source=None):
        assert bid not in self.slot and self.slot[parent] < slot
        self.slot[bid], self.parent[bid], self.signer[bid] = slot, parent, signer
        self.source[bid] = source
        self.anc[bid] = self.anc[parent] | {bid}
        self.order.append(bid)
        return bid

    def chain(self, b):
        out = []
        while b is not None:
            out.append(b)
            b = self.parent[b]
        return out[::-1]

    def normal(self, b):
        return len(self.anc[b]) - 1

    def conflict(self, a, b):
        return a not in self.anc[b] and b not in self.anc[a]

    # Checkpoint of epoch e on the chain ending at b: the state after slot
    # W*e - 1, identified by the last normal block at or before that slot
    # (placeholders are deterministic, so this fixes the state).
    def cp(self, b, e):
        while self.slot[b] >= W * e:
            b = self.parent[b]
        return b


def window_final(tree, b):
    """Single-window candidate evaluated on the chain ending at block b.

    Returns the set of slots h <= slot(b) for which slots h-6..h on this
    chain hold 5 distinct signers, i.e. prefix <= h-7 is declared final."""
    chain = [x for x in tree.chain(b) if x != G]
    out = []
    for h in range(tree.slot[b] + 1):
        signers = {tree.signer[x] for x in chain if h - 6 <= tree.slot[x] <= h}
        if len(signers) >= Q:
            out.append(h)
    return out


def window_prefix(tree, b, h):
    """Normal blocks with slot <= h-7 on the chain of b."""
    return frozenset(x for x in tree.chain(b) if x != G and tree.slot[x] <= h - 7)


def single_window_conflicts(tree):
    finals = set()
    for b in tree.order:
        for h in window_final(tree, b):
            finals.add((h - 7, window_prefix(tree, b, h)))
    for (s1, p1), (s2, p2) in combinations(sorted(finals, key=lambda f: f[0]), 2):
        lo, hi = (p1, p2) if s1 <= s2 else (p2, p1)
        cut = min(s1, s2)
        if lo != frozenset(x for x in hi if tree.slot[x] <= cut):
            return (s1, sorted(p1)), (s2, sorted(p2))
    return None


# --------------------------------------------------------------------------
# Part A: concrete traces for the single-window candidate.

def longest(tree, view, allowed=lambda b: True):
    cand = [b for b in view if allowed(b)]
    return max(cand, key=lambda b: (tree.normal(b), tree.slot[b], b)) if cand else None


def evidence_in_view(tree, view):
    """Targets a node has seen proven by 5 signers in one window."""
    out = set()
    for b in view:
        for h in window_final(tree, b):
            out.add(frozenset(window_prefix(tree, b, h)))
    return out


def signers_after_fork(tree, head, other):
    fork = max(tree.anc[head] & tree.anc[other], key=lambda x: tree.slot[x])
    return {tree.signer[x] for x in tree.anc[head] - tree.anc[fork]}


POLICIES = {
    # name -> may an honest node whose previous signature is on `own` now sign
    # a child of `head` given its `view`?
    "no lock": lambda t, own, head, view: True,
    "lock after seeing 5 signers": lambda t, own, head, view: all(
        all(x in t.anc[head] for x in p) for p in evidence_in_view(t, view)),
    "lock on own signature, unlock on 4/7 rival": lambda t, own, head, view: (
        own is None or own in t.anc[head]
        or len(signers_after_fork(t, head, own)) >= 4),
    "lock on own signature, unlock on 5/7 rival": lambda t, own, head, view: (
        own is None or own in t.anc[head]
        or len(signers_after_fork(t, head, own)) >= 5),
    "permanent lock": lambda t, own, head, view: own is None or own in t.anc[head],
}

BYZ = {5, 6}


def trace_hidden_switch():
    """Hidden signatures + cross-window fork switch, no same-slot double sign.

    X: 0 1 2 . . 5 6 0 1        (5 and 6 Byzantine, X5..X8 hidden from 2)
    Y:       3 4 . . . . . 3 4 5 6 . . 2 3   (3, 4 partitioned from X)
    X0 is final at slot 7 (slots 1..7 signed by 1 2 5 6 0); prefix Y3 Y4 is
    final at slot 16 (slots 10..16 signed by 3 4 5 6 2)."""
    t = Tree()
    steps = [  # (block, slot, parent, signer, honest view when producing)
        ("X0", 0, G, 0, {G}),
        ("X1", 1, "X0", 1, {"X0"}),
        ("X2", 2, "X1", 2, {"X1"}),
        ("Y3", 3, G, 3, {G}),
        ("Y4", 4, "Y3", 4, {"Y3"}),
        ("X5", 5, "X2", 5, None),
        ("X6", 6, "X5", 6, None),
        ("X7", 7, "X6", 0, {"X6"}),
        ("X8", 8, "X7", 1, {"X7"}),
        ("Y10", 10, "Y4", 3, {"Y4"}),
        ("Y11", 11, "Y10", 4, {"Y10"}),
        ("Y12", 12, "Y11", 5, None),
        ("Y13", 13, "Y12", 6, None),
        ("X14", 14, "X8", 0, {"X8"}),
        ("X15", 15, "X14", 1, {"X14"}),
        ("Y16", 16, "Y13", 2, {"X2", "Y13"}),   # 2 never saw X5..X8
        ("Y17", 17, "Y16", 3, {"Y16"}),
    ]
    return t, steps


def replay(policy, t, steps):
    """Returns (honest?, first violating step) under the policy."""
    own = {}
    for bid, slot, parent, signer, seen in steps:
        assert slot % N == signer
        if seen is not None:   # honest producer
            view = set().union(*(t.anc[x] for x in seen))
            if longest(t, view) != parent:
                return False, (bid, "not the fork-choice head")
            if not POLICIES[policy](t, own.get(signer), parent, view):
                return False, (bid, "lock forbids")
        t.add(bid, slot, parent, signer)
        if seen is not None:
            own[signer] = bid
    return True, None


def part_a():
    print("== A. single-window candidate, concrete traces")
    for name in POLICIES:
        t, steps = trace_hidden_switch()
        ok, why = replay(name, t, steps)
        if ok:
            c = single_window_conflicts(t)
            assert c, name
            print(f"  {name:44s} UNSAFE: conflicting final prefixes {c}")
        else:
            print(f"  {name:44s} trace rejected at {why}")
    # Same-slot double signing never happens in the trace.
    t, steps = trace_hidden_switch()
    slots = [s for _, s, _, _, _ in steps]
    assert len(slots) == len(set(slots))

    # Liveness: 4/3 partition, all 7 honest, then full synchrony forever.
    print("  4/3 partition for 2 windows, then full sync for 10 windows:")
    for name in POLICIES:
        progress = partition_then_sync(name)
        print(f"  {name:44s} new final targets after reconnect: {progress}")
    assert partition_then_sync("permanent lock") == 0
    assert partition_then_sync("lock on own signature, unlock on 5/7 rival") == 0


def partition_then_sync(policy, groups=({0, 1, 2, 3}, {4, 5, 6}), split=14, end=84):
    t = Tree()
    own, seen = {}, {m: {G} for m in range(N)}
    finals_at_join = None
    for s in range(end):
        m = s % N
        if s == split:
            finals_at_join = set(final_targets(t))
        if s >= split:
            seen = {k: set(t.order) for k in range(N)}
        view = seen[m]
        mine = own.get(m)
        allowed = lambda b: POLICIES[policy](t, mine, b, view)
        head = longest(t, view, allowed)
        if head is None:
            continue
        b = t.add(f"b{s}", s, head, m)
        own[m] = b
        for g in groups:
            if m in g and s < split:
                for k in g:
                    seen[k].add(b)
    return len(set(final_targets(t)) - finals_at_join)


def final_targets(tree):
    return {(h - 7, window_prefix(tree, b, h)) for b in tree.order
            for h in window_final(tree, b)}


# --------------------------------------------------------------------------
# Part B: revision = FFG votes carried by normal block signatures.
#
# Window e covers slots 7e..7e+6; each member produces exactly one slot per
# window.  A normal block in window e >= 1 is a vote (source -> target) with
# target = checkpoint e of its own chain and source = (epoch, block) declared
# in the signed header.  Justified: genesis, or a target with 5 distinct
# signers on one link whose source is justified, earlier, and the checkpoint
# of the target's chain at that epoch.  Finalized: justified c with a 5-signer
# link c -> checkpoint c.epoch + 1.  Honest producers persist
# (source epoch, target epoch) before signing, use the highest justified
# checkpoint they know as source, extend a head under it and never surround.

def links(tree, blocks):
    out = {}
    for b in blocks:
        src = tree.source.get(b)
        e = tree.slot[b] // W
        if b == G or src is None or e < 1:
            continue
        tgt = (e, tree.cp(tree.parent[b], e))
        out.setdefault((src, tgt), set()).add(tree.signer[b])
    return out


def ffg(tree, blocks, committee=frozenset(range(N))):
    ls = links(tree, blocks)
    just = {(0, G)}
    for (s, t), who in sorted(ls.items(), key=lambda kv: kv[0][1][0]):
        if (s in just and s[0] < t[0] and s[1] in tree.anc[t[1]]
                and tree.cp(t[1], s[0]) == s[1] and len(who & committee) >= Q):
            just.add(t)
    final = {s for (s, t), who in ls.items()
             if s in just and t in just and t[0] == s[0] + 1
             and s[1] in tree.anc[t[1]] and len(who & committee) >= Q}
    return just, final | {(0, G)}


def ffg_conflict(tree, final):
    for a, b in combinations(final, 2):
        if tree.conflict(a[1], b[1]):
            return a, b
    return None


class Honest:
    def __init__(self, m):
        self.m, self.view = m, {G}
        self.rec = (0, 0)           # persisted (source epoch, target epoch)

    def act(self, tree, s, persist=True):
        e = s // W
        just, _ = ffg(tree, self.view)
        h = max(just, key=lambda c: (c[0], c[1]))
        cand = [b for b in self.view if h[1] in tree.anc[b] and tree.cp(b, h[0]) == h[1]
                and tree.slot[b] < s]
        if not cand:
            return None
        head = max(cand, key=lambda b: (tree.slot[b], tree.normal(b), b))
        if e >= 1:
            if e <= self.rec[1] or h[0] < self.rec[0]:
                return None         # would double vote or surround: abstain
            if persist:
                self.rec = (h[0], e)
        bid = tree.add(f"{self.m}@{s}", s, head, self.m, h if e >= 1 else None)
        self.view.add(bid)
        return bid


def ffg_trace_hidden_switch():
    """Part A's adversary against the revision: same partition and hiding."""
    t = Tree()
    nodes = {m: Honest(m) for m in range(N) if m not in BYZ}
    groups = [{0, 1, 2}, {3, 4}]
    for s in range(42):
        m = s % N
        if m in BYZ:
            # Byzantine: build on every honest tip with every known source.
            for tip in {max(n.view, key=lambda b: t.slot[b]) for n in nodes.values()}:
                just, _ = ffg(t, t.order)
                for src in just:
                    if src[1] in t.anc[tip] and src[0] < s // W:
                        bid = f"z{s}-{len(t.order)}"
                        t.add(bid, s, tip, m, src)
                        for n in nodes.values():
                            if tip in n.view:
                                n.view |= t.anc[bid]
            continue
        b = nodes[m].act(t, s)
        if b:
            for g in groups:
                if m in g:
                    for k in g:
                        nodes[k].view |= t.anc[b]
    _, final = ffg(t, t.order)
    return ffg_conflict(t, final)


def fuzz(trials, seed, persist=True, restart_p=0.0, byz=BYZ, slots=42, mode="ffg"):
    """Random adversary: dynamic partitions (re-drawn at random slots, so
    honest members switch forks across windows), lossy delivery inside a
    group, Byzantine producers that extend every group's tip with every
    source (no same-slot limit) plus random blocks, optional restarts."""
    rnd = random.Random(seed)
    bad = 0
    for trial in range(trials):
        t = Tree()
        nodes = {m: Honest(m) for m in range(N) if m not in byz}
        heal = rnd.choice([21, 28, 35, slots])
        groups = split(rnd, nodes)
        for s in range(slots):
            m = s % N
            if s < heal and rnd.random() < 0.15:
                groups = split(rnd, nodes)
            if restart_p and rnd.random() < restart_p:
                n = nodes[rnd.choice(list(nodes))]
                keep = [x for x in n.view if rnd.random() < 0.3]
                n.view = set().union({G}, *(t.anc[x] for x in keep))
                if not persist:
                    n.rec = (0, 0)
            if m in byz:
                e = s // W
                for g in (groups if s < heal else [set(nodes)]):
                    view = set().union(*(nodes[k].view for k in g))
                    tips = sorted(view, key=lambda b: (t.slot[b], b))[-2:]
                    just, _ = ffg(t, view) if mode == "ffg" else ({(0, G)}, None)
                    for tip in tips:
                        srcs = [c for c in just if c[0] < e and t.cp(tip, c[0]) == c[1]
                                and c[1] in t.anc[tip]] if e >= 1 else [None]
                        for src in (srcs or [None])[-2:]:
                            bid = t.add(f"z{s}-{len(t.order)}", s, tip, m, src)
                            for k in g:
                                if rnd.random() < 0.9:
                                    nodes[k].view |= t.anc[bid]
                for _ in range(rnd.randint(0, 2)):
                    parent = rnd.choice(t.order)
                    if t.slot[parent] < s:
                        srcs = [(k, t.cp(parent, k)) for k in range(e)] or [None]
                        bid = t.add(f"z{s}-{len(t.order)}", s, parent, m,
                                    rnd.choice(srcs) if e >= 1 else None)
                        for n in nodes.values():
                            if rnd.random() < 0.3:
                                n.view |= t.anc[bid]
            elif rnd.random() < 0.95:
                n = nodes[m]
                if mode == "ffg":
                    b = n.act(t, s, persist)
                else:
                    b = t.add(f"{m}@{s}", s, longest(t, n.view), m)
                    n.view.add(b)
                if b:
                    deliver(t, rnd, nodes, m, b, groups if s < heal else None)
            if s >= heal:
                for n in nodes.values():
                    if rnd.random() < 0.8:
                        n.view = set(t.order)
        if mode == "ffg":
            _, final = ffg(t, t.order)
            bad += ffg_conflict(t, final) is not None
        else:
            bad += single_window_conflicts(t) is not None
    return bad


def split(rnd, nodes):
    hs = list(nodes)
    rnd.shuffle(hs)
    if rnd.random() < 0.2:
        return [set(hs)]
    k = rnd.randint(1, len(hs) - 1)
    return [set(hs[:k]), set(hs[k:])]


def deliver(t, rnd, nodes, m, b, groups):
    for k, n in nodes.items():
        same = groups is None or any(m in g and k in g for g in groups)
        if k == m or (same and rnd.random() < 0.85):
            n.view |= t.anc[b]


def ffg_partition_then_sync(groups, byz=frozenset(), split=21, end=84):
    """Liveness: returns the slot of the first new finalized checkpoint."""
    t = Tree()
    nodes = {m: Honest(m) for m in range(N) if m not in byz}
    base = None
    for s in range(end):
        m = s % N
        if s == split:
            base = ffg(t, t.order)[1]
        if s >= split:
            for n in nodes.values():
                n.view = set(t.order)
        if m in nodes:
            b = nodes[m].act(t, s)
            if b:
                for g in groups:
                    if m in g:
                        for k in g:
                            if k in nodes:
                                nodes[k].view |= t.anc[b]
        if base is not None:
            final = ffg(t, t.order)[1]
            assert ffg_conflict(t, final) is None
            new = [c for c in final - base if c[0] >= 1]
            if new:
                return s, max(new)
    return None


def part_b(trials, seed):
    print("== B. revision: block signatures as FFG votes on aligned windows")
    assert ffg_trace_hidden_switch() is None
    print("  part A adversary (hide + partition + Byzantine on both tips): no conflict")
    for groups, byz, label in [
            (({0, 1, 2, 3}, {4, 5, 6}), frozenset(), "4/3 split, 7 honest"),
            (({0, 1, 2}, {3, 4}), frozenset(BYZ), "3/2 split, 2 silent Byzantine"),
            (({0, 1, 2, 3, 4, 5, 6},), frozenset(BYZ), "no split, 2 silent Byzantine")]:
        r = ffg_partition_then_sync(groups, byz)
        assert r is not None, label
        print(f"  {label:32s} reconnect at slot 21 -> first new final at slot {r[0]}, cp epoch {r[1][0]}")
    # Sanity: the same adversary must break the weaker settings.
    naive = fuzz(trials, seed, mode="naive")
    print(f"  fuzz single-window + longest chain:   {naive}/{trials} runs with conflicting finality")
    assert naive > 0
    three = fuzz(trials, seed, byz={4, 5, 6})
    print(f"  fuzz revision with 3 Byzantine:       {three}/{trials}")
    assert three > 0
    bad = fuzz(trials, seed)
    print(f"  fuzz revision, 2 Byzantine:           {bad}/{trials}")
    assert bad == 0
    bad = fuzz(trials, seed + 1, restart_p=0.3)
    print(f"  fuzz revision, restarts keep record:  {bad}/{trials}")
    assert bad == 0


# --------------------------------------------------------------------------
# Part C: bounded exhaustive window-level model of the revision.
#
# Checkpoints are (epoch, branch).  Branch B forks from genesis, C shares A's
# epoch-1 checkpoint and forks at epoch 2.  Two Byzantine members add their
# votes to every link.  Honest members may vote ANY link whose source is
# justified, as long as their persisted record allows it (over-approximating
# "highest known justified source" under arbitrary message delay).

FORK = {"A": 1, "B": 1, "C": 2, "D": 3}   # epoch at which a branch leaves A


def canon(c):
    e, b = c
    if e == 0:
        return (0, "G")
    return (e, "A") if e < FORK[b] else c


def is_anc(a, b):
    a, b = canon(a), canon(b)
    return a[0] <= b[0] and (a[0] == 0 or canon((a[0], b[1])) == a)


def committee_moves(recs, links, k):
    """Outcomes of one committee's 5 honest members for one window.

    recs: sorted tuple of persisted source epochs (the target epoch always
    grows by one window, so only the source epoch constrains surround votes).
    Reduction (sound for finding violations): with 5 honest members a link
    needs k honest votes to count (k = 3 with 2 Byzantine helping), so at most
    one link per window reaches quorum when k = 3.  Votes that do not reach
    quorum only raise their signer's record, which can only remove future
    options, so it suffices to explore "exactly k members vote one link, the
    others abstain", for every way of picking those members by record.
    Returns a set of (counted link or None, new sorted records)."""
    out = {(None, recs)}
    for link in links:
        se = link[0][0]
        able = [i for i, r in enumerate(recs) if r <= se]
        for pick in combinations(able, k):
            if any(recs[i] == recs[j] and j not in pick and j < i for i in pick for j in able):
                continue    # members with equal records are interchangeable
            nr = list(recs)
            for i in pick:
                nr[i] = se
            out.add((link, tuple(sorted(nr))))
    return out


def explore(plan, branches=("A", "B"), amnesia=False):
    """Bounded exhaustive search.  plan[i] is who signs window i+1:
    "O" / "N" one committee (5 honest + 2 Byzantine each), "J" joint window
    (link needs 5/7 of O and 5/7 of N), "P" pooled window (any 5 distinct of
    the 14).  "N" windows may use any justified source, "Nf" only checkpoints
    finalized so far or justified by N, "Nj" only checkpoints justified by a
    joint or N link.  Returns
    (counterexample or None, states visited)."""
    G0 = (0, "G")
    zero = (0,) * 5
    # state: justified, finalized, O records, N records, restart pending,
    # checkpoints justified by joint or N links (eligible "Nj" sources)
    frontier = {(frozenset([G0]), frozenset([G0]), zero, zero, amnesia, frozenset())}
    trail = {}
    visited = 0
    for e, mode in enumerate(plan, 1):
        nxt = set()
        who = mode[0]
        targets = sorted({canon((e, b)) for b in branches})
        for state in frontier:
            just, final, ro, rn, forget, nsrc = state
            visited += 1
            srcs = {"Nf": final | nsrc, "Nj": nsrc}.get(mode, just)
            links = [(s, t) for t in targets for s in sorted(srcs)
                     if s[0] < e and is_anc(s, t)]
            k = 1 if who == "P" else Q - 2
            variants = [(ro, rn, forget)]
            if forget:   # one honest member restarts without its record
                # "window": it may only resume with a source checkpoint from
                # the restart window or later (rec := e) - see report.
                z = e if amnesia == "window" else 0
                for i in range(5):
                    if who in "OJP":
                        variants.append((tuple(sorted(ro[:i] + (z,) + ro[i + 1:])), rn, False))
                    if who in "NJP":
                        variants.append((ro, tuple(sorted(rn[:i] + (z,) + rn[i + 1:])), False))
            for o_recs, n_recs, fg in variants:
                om = committee_moves(o_recs, links, k) if who in "OJP" else {(None, o_recs)}
                nm = committee_moves(n_recs, links, k) if who in "NJP" else {(None, n_recs)}
                for o_link, o_new in om:
                    for n_link, n_new in nm:
                        if who == "O":
                            ok = {o_link}
                        elif who == "N":
                            ok = {n_link}
                        elif who == "J":
                            ok = {o_link} if o_link == n_link else set()
                        else:    # pooled: 1 honest + 4 Byzantine of 14 suffice
                            ok = {o_link, n_link}
                        ok.discard(None)
                        ok = {(s, t) for s, t in ok if s in just}
                        nj = just | {t for _, t in ok}
                        nf = final | {s for s, t in ok if t[0] == s[0] + 1}
                        nn = nsrc | {t for _, t in ok} if who in "JN" else nsrc
                        ns = (frozenset(nj), frozenset(nf), o_new, n_new, fg, frozenset(nn))
                        if ns not in trail and ns != state:
                            trail[ns] = (state, e, who, frozenset(ok))
                        for a, b in combinations(nf, 2):
                            if not is_anc(a, b) and not is_anc(b, a):
                                return path(trail, ns), visited
                        nxt.add(ns)
        frontier = nxt
    return None, visited + len(frontier)


def path(trail, s):
    out, seen = [], set()
    while s in trail and s not in seen:
        seen.add(s)
        prev, e, who, ok = trail[s]
        out.append((e, who, sorted(ok)))
        s = prev
    return out[::-1]


def part_c():
    print("== C. bounded exhaustive window-level search (5 honest + 2 Byzantine)")
    for windows, br in [(6, ("A", "B")), (5, ("A", "B", "C")), (4, ("A", "B", "C", "D"))]:
        cex, n = explore(["O"] * windows, br)
        assert cex is None
        print(f"  revision, {windows} windows, {len(br)} branches: {n} states, no conflicting finality")
    cex, n = explore(["O"] * 4, ("A", "B"), amnesia=True)
    assert cex is not None
    print(f"  one restart that loses the signing record: conflict ({n} states)")
    for e, who, ok in cex:
        print(f"    window {e}: justified links {ok}")
    cex, n = explore(["O"] * 5, ("A", "B", "C"), amnesia="window")
    assert cex is None
    print(f"  restart without record, resume only with source epoch >= restart window: "
          f"{n} states, safe")
    liveness_from_reachable()


def liveness_from_reachable(windows=4, branches=("A", "B", "C")):
    """Every state reachable under the over-approximate honest behaviour
    (any allowed vote, any subset abstaining, no reduction) still lets five
    synchronized honest members vote highest-justified -> next window:
    no two justified checkpoints share a window and no record blocks it.
    Five such votes justify the next checkpoint and the window after
    finalizes it, even with both Byzantine members silent."""
    G0 = (0, "G")
    frontier = {(frozenset([G0]), (0,) * 5)}
    for e in range(1, windows + 1):
        nxt = set()
        targets = sorted({canon((e, b)) for b in branches})
        for just, recs in frontier:
            opts = [None] + [(s, t) for t in targets for s in sorted(just)
                             if s[0] < e and is_anc(s, t)]
            for picks in product(opts, repeat=5):
                if any(v is not None and v[0][0] < r for r, v in zip(recs, picks)):
                    continue
                tally = {}
                for v in picks:
                    if v is not None:
                        tally[v] = tally.get(v, 0) + 1
                nj = just | {t for (s, t), c in tally.items() if c + 2 >= Q}
                nr = tuple(sorted(r if v is None else v[0][0] for r, v in zip(recs, picks)))
                nxt.add((frozenset(nj), nr))
        frontier = nxt
        for just, recs in frontier:
            top = max(c[0] for c in just)
            tops = [c for c in just if c[0] == top]
            assert len(tops) == 1, tops
            assert all(top >= r for r in recs)
    print(f"  liveness after sync: {len(frontier)} reachable states after {windows} windows "
          "(no reduction); highest justified unique per window and never blocked by records")


def handover():
    print("== D. committee hand-over: old O, disjoint new N (5 honest + 2 Byzantine each)")
    cases = [
        (["O", "O", "N", "N"], "switch by slot, N may use any justified source", True),
        (["O", "O", "Nf", "Nf"], "N must start from an O-finalized checkpoint", True),
        (["O", "O", "P", "P"], "pool O and N signatures (5 of 14)", True),
        (["O", "O", "J", "N", "N"], "joint window, then N from any source", True),
        (["O", "O", "J", "Nj", "Nj", "Nj"], "joint window, then N from joint/N sources", False),
        (["O", "O", "J", "J", "Nj", "Nj"], "two joint windows, then N from joint/N", False),
        (["O", "O", "O", "J", "Nj", "Nj", "Nj"], "3 O, joint, 3 N", False),
    ]
    for plan, label, unsafe in cases:
        for br in (("A", "B"), ("A", "B", "C")):
            cex, n = explore(plan, br)
            assert (cex is not None) == unsafe, (label, br, cex)
            if cex and br == ("A", "B"):
                shown = cex
        print(f"  {label:48s} {'UNSAFE' if unsafe else 'safe  '} ({n} states, 3 branches)")
        if unsafe:
            for e, who, ok in shown:
                print(f"    window {e} ({who}): justified links {ok}")


if __name__ == "__main__":
    args = sys.argv[1:]
    trials = int(args[args.index("--fuzz") + 1]) if "--fuzz" in args else 2000
    seed = int(args[args.index("--seed") + 1]) if "--seed" in args else 12
    part_a()
    part_b(trials, seed)
    part_c()
    handover()
    print("all checks passed")
