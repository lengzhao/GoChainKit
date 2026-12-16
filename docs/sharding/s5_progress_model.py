"""Two-shard height model. No forks, locks, network delays or competing votes."""
from typing import NamedTuple


class State(NamedTuple):
    final: int
    justified: int


def advance(s, limit, head, mode):
    f, j = s
    if limit <= j:
        return s
    if mode == "head":
        if limit < head:
            return s
        target = head
    elif mode == "next":
        target = j + 1
    elif mode == "highest":
        target = limit
    elif mode == "two":
        # Two links with the same source J, when both are available.
        return State(j, limit)
    elif mode == "reserve":
        # After a jump, finish the adjacent link before attempting another.
        target = j + 1 if j > f + 1 else max(j + 1, limit - 1)
    else:
        raise ValueError(mode)
    assert j < target <= limit
    return State(j if target == j + 1 else f, target)


def run(mode, rounds, k=30, head=148, pair=(State(116, 117), State(87, 88))):
    for _ in range(rounds):
        a, b = pair
        pair = (advance(a, min(head, b.final + k), head, mode),
                advance(b, min(head, a.final + k), head, mode))
        head += 1  # one normal block carries one link (up to two in mode two)
    return head, pair


if __name__ == "__main__":
    for mode in ("head", "highest", "next", "reserve", "two"):
        for rounds in (1, 2, 10, 120):
            h, pair = run(mode, rounds)
            print(mode, rounds, h, [(s.final, s.justified) for s in pair])
    for mode in ("head", "highest"):
        assert [s.final for s in run(mode, 120)[1]] == [116, 87]
    assert all(s.final == 265 for s in run("reserve", 120)[1])
    for k in (1, 2, 3, 4, 5, 10, 30):
        h, pair = run("reserve", 120, k, 40, (State(0, 0), State(0, 0)))
        print("K", k, "head", h, "final", pair[0].final)

    assert run("next", 120)[1] == (State(235, 236), State(207, 208))
    assert all(s.final == 266 for s in run("two", 120)[1])
    # A late switch of policy cannot undo an earlier jump to the ceiling.
    stuck = (State(116, 117), State(87, 146))
    assert run("reserve", 120, pair=stuck)[1] == stuck
    # Unsigned placeholders carry no new certificates. A rule requiring
    # that every missing slot be filled AND forbidding >L fills has no
    # legal successor after L+1 missed slots, absent a recovery exception.
    def restart_possible(missed, cap):
        return all(i <= cap for i in range(1, missed + 1))

    assert restart_possible(3, 3) and not restart_possible(4, 3)

    # Fixed equal-weight membership, same height and voting domain.
    from itertools import combinations
    for q, expected in ((4, 1), (5, 3)):
        groups = [set(v) for v in combinations(range(7), q)]
        overlap = min(len(x & y) for x, y in combinations(groups, 2))
        assert overlap == expected
        print("votes", q, "minimum intersection", overlap)

    # Even with all child placeholder data, no child quorum means no
    # advance in the child's finality. The parent hits a fixed ceiling.
    parent = State(87, 88)
    child_final = 87
    for head in range(100, 1100):
        parent = advance(parent, min(head, child_final + 30), head, "next")
    assert parent == State(116, 117)
    print("child final", child_final, "parent", parent)

    # A118 anchors B88. Assume validated data and root quorum.
    def anchor_progress(require_child_final, voters):
        a = b = False
        for _ in range(3):
            a = a or not require_child_final or b
            b = b or (a and len(set(voters)) >= 4)
        return a, b

    assert anchor_progress(True, range(4)) == (False, False)
    assert anchor_progress(False, range(4)) == (True, True)
    assert anchor_progress(False, [0, 0, 1, 2]) == (True, False)
    print("parent anchor dependency checks passed")
