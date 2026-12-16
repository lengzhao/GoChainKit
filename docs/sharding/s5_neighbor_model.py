"""Finite checks, not a network simulator. Paths are tuples of block IDs."""
from itertools import combinations, product


def extends(path, prefix):
    return path[:len(prefix)] == prefix


def declared(anchor, branch, headers, epoch):
    # Inputs abstract already validated signatures, schedules and parent chain.
    # (signed path, declared final prefix, epoch, member or None for a filler)
    return len({m for path, final, e, m in headers
                if m is not None and e == epoch and extends(branch, path)
                and extends(path, final) and extends(final, anchor)}) >= 4


def check_safety():
    groups = list(map(set, combinations(range(7), 4)))
    # No assumption of honest intersection for two ordinary majorities.
    assert {0, 1, 2, 3} & {0, 4, 5, 6} == {0}
    # In a given epoch, only faulty members can declare outside the unique
    # true parent prefix. Enumerate every fault set up to 2, not just one.
    checks = 0
    for n in range(3):
        for bad in map(set, combinations(range(7), n)):
            for group in groups:
                assert len(group - bad) >= 2
                checks += 1
    x, y = ('P0', 'X'), ('P0', 'Y')
    a = x + ('a', 'b', 'c', 'd', 'e', 'f', 'g')
    b = y + ('h',)
    headers = [(a[:3], x, 1, 0), (a[:4], x, 1, 1), (a[:5], a[:3], 1, 2),
               (a[:6], x, 1, 0), (a[:7], x, 1, None), (a[:8], x, 2, 3),
               (b, y, 1, 3)]
    assert not declared(x, a, headers, 1)
    headers.append((a, a[:5], 1, 3))
    assert declared(x, a, headers, 1) and not declared(y, b, headers, 1)
    assert not declared(a[:3], a, headers, 1)
    # If honest signers can assert local head as final, both forks pass.
    for p, group in [(x, [0, 1, 2, 3]), (y, [0, 4, 5, 6])]:
        chain = p + tuple(str(m) for m in group)
        false_headers = [(chain[:3+i], p, 1, m) for i, m in enumerate(group)]
        assert declared(p, chain, false_headers, 1)
    print("parent truth assumption:", checks, "fault-set/quorum pairs; false-head counterexample reproduced")


def advance(state, counts, reverse_wait=False, stale_lock=False):
    # One fixed target per shard. Count *new* eligible distinct signers in
    # each step. Threshold availability abstracts committee participation.
    # A100 -> B130 -> C160. C is the root. No A-to-C messages.
    a, b, c = counts
    s = set(state)
    if a >= 4:
        s.add("A.support")
    if b >= 4 and "A.support" in state and (not reverse_wait or "A.final" in state):
        s.add("B.support")
    if c >= 5 and "B.support" in state and not stale_lock:
        s.add("C.final")
    if c >= 4 and "C.final" in state:
        s.add("C.declared")
    if {"C.declared", "B.support"} <= state:
        s.add("B.final")
    if b >= 4 and "B.final" in state:
        s.add("B.declared")
    if {"B.declared", "A.support"} <= state:
        s.add("A.final")
    return s


def settle(counts, start=(), **kw):
    state = set(start)
    for _ in range(9):
        nxt = advance(state, counts, **kw)
        if nxt == state:
            return state
        state = nxt
    raise AssertionError("no fixed point")


def check_progress():
    healthy = (4, 4, 5)
    for counts in product(range(8), repeat=3):
        a, b, c = counts
        s = settle(counts)
        assert ("A.final" in s) == (a >= 4 and b >= 4 and c >= 5)
        assert "A.final" in settle(healthy, s)
    assert settle(healthy, reverse_wait=True) == {"A.support"}
    assert "C.final" not in settle(healthy, stale_lock=True)
    paused = settle((4, 3, 5), {"A.support", "B.support", "C.final"})
    assert "B.final" in paused and "A.final" not in paused
    assert "A.final" in settle(healthy, paused)
    # Four of five online signers locked on X, one signer free. Changing
    # head or waiting cannot produce the missing higher prepare proof.
    locks = [("X", 21)] * 4 + [(None, 0)]
    def preparers(target, proof_round):
        return sum(old in (None, target) or proof_round > r for old, r in locks)

    assert preparers("Y", 21) == 1 and preparers("X", 0) == 5
    assert preparers("Y", 22) == 5  # Only if a valid proof already exists.
    # B130 depends on a minority A100. Signing B131+ without validating
    # the inherited reference would incorrectly support B130 via descendants.
    dependencies = [1, 4, 4, 4, 4]
    assert sum(n >= 4 for n in dependencies) == 4
    assert sum(min(dependencies[:i+1]) >= 4 for i in range(len(dependencies))) == 0
    print("512 signer-count cases; reverse wait, orphaned lock and silent parent reproduced")


if __name__ == "__main__":
    check_safety()
    check_progress()
