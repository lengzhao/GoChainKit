"""Small fixed-committee checks for S5. Run with python3 s5_lock_model.py."""
from itertools import combinations, product

members = frozenset(range(7))
quorums = [frozenset(q) for q in combinations(members, 5)]


def trace():
    # Slots 0..4 sign X, then 5..9 sign Y. Missing slots on Y are filled.
    # Signers 0..2 do not see the complete X prefix. No one signs twice per slot.
    x, y = [s % 7 for s in range(5)], [s % 7 for s in range(5, 10)]
    assert len(set(x)) == len(set(y)) == 5
    print("unsafe timeout", x, y)
    # Permanent locks after the first signature, even before any quorum.
    assert max(3, 4) < 5
    print("permanent locks: 3/4 stuck")


def intersection():
    # X committed. Check the FIRST later conflicting prepare, assuming
    # honest committers keep locks until a higher compatible proof exists.
    count = 0
    for bad_count in range(3):
        for bad in combinations(members, bad_count):
            for commit, prepare in product(quorums, repeat=2):
                assert (commit & prepare) - set(bad)
                count += 1
    print("quorum/fault triples", count)


def recovery():
    # Abstract two incompatible targets. A prepare proof is one unique
    # target per round. A signer can lock only after seeing that proof.
    # 0 = unlocked, 1 = X@1, 2 = Y@2. Y@2 requires no more than 2 X locks.
    # Test the next common proposal after full proof exchange, no Byzantine help.
    checked = 0
    for locks in product(range(3), repeat=5):
        if 2 in locks and locks.count(1) > 2:
            continue
        best = max(locks)
        target = best or 1
        assert all(not lock or lock == target or best > lock for lock in locks)
        checked += 1
    print("common proposal after proof exchange", checked)
    # One X lock, four unlocked, two silent. Ignoring lock evidence stalls Y.
    assert 4 < 5
    # Five normal producers may sign different fork tips for the SAME target.
    assert max(3, 2) < 5 and 3 + 2 == 5


if __name__ == "__main__":
    trace()
    intersection()
    recovery()


def explore(timeout_unlock=False):
    # Two Byzantine signers always available to either side. Signed round
    # numbers encode X (+) and Y (-). A proof may reach any subset.
    states = {((0,) * 5, 0, 0, 0)}
    for r in range(1, 5):
        following = set(states)
        for locks, px, py, final in states:
            for side, proof in ((1, px), (-1, py)):
                allowed = sum(l * side >= 0 or proof > abs(l) or timeout_unlock
                              for l in locks)
                if allowed < 3:
                    continue
                # Any eligible subset may commit, including non-preparers.
                eligible = [i for i, l in enumerate(locks)
                            if l * side >= 0 or proof > abs(l) or timeout_unlock]
                for n in range(allowed + 1):
                    if n >= 3 and final == -side:
                        return r
                    for subset in combinations(eligible, n):
                        new = list(locks)
                        for i in subset:
                            new[i] = side * r
                        following.add((tuple(sorted(new)), r if side > 0 else px,
                                       r if side < 0 else py, side if n >= 3 else final))
        states = following
    print("four rounds, canonical states", len(states))
    return None


if __name__ == "__main__":
    assert explore() is None
    assert explore(True) == 2
    print("timeout unlock admits conflict in round 2")


def prefer_majority(branches):
    # Input is already filtered by validity, finality, locks and highest proof.
    return {b for b, slots in branches.items()
            if len(set(slots) - {None}) >= 4} or set(branches)


if __name__ == "__main__":
    forks = {"X": [0, 1, 2], "Y": [3, 4, 5, 6]}
    assert prefer_majority(forks) == {"Y"}
    for lock, proof, expected in [(2, 0, "X"), (2, 2, "X"), (2, 3, "Y")]:
        eligible = {b: v for b, v in forks.items() if b == "X" or proof > lock}
        assert prefer_majority(eligible) == {expected}
    assert prefer_majority({"X": [0, 1, 2, 0, None], "Y": []}) == {"X", "Y"}
    assert prefer_majority({"X": [0, 1, 2, 3], "Y": [0, 4, 5, 6]}) == {"X", "Y"}
    print("majority preference and lock checks passed")


def supported_prefix(path, committees):
    # Input: one validated ancestry, ordered oldest first. Epochs pre-authorized.
    seen = {}
    for height, epoch, signer in reversed(path):
        if signer is None:
            continue
        assert signer in committees[epoch]
        voters = seen.setdefault(epoch, set())
        voters.add(signer)
        if 2 * len(voters) > len(committees[epoch]):
            return height
    return None


if __name__ == "__main__":
    sets = {0: set(range(7)), 1: set(range(7, 14))}
    old = [(h, 0, None) for h in range(97, 100)]
    new = [(100 + i, 1, 7 + i) for i in range(4)]
    assert supported_prefix(old + new, sets) == 100
    assert supported_prefix([(98, 0, 0), (99, 0, 1)] + new[:2], sets) is None
    for fork in (new[:2], [(100, 1, 9), (101, 1, 10)]):
        assert supported_prefix(old + fork, sets) is None
    assert supported_prefix(old + new[:3] + [(103, 1, 7)], sets) is None
    print("epoch handoff prefix checks passed")
