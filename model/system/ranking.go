package system

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

const rankingKey = "shard/elect/top"

// ReadRanking returns up to 2N ranked candidates at the supplied block, independently
// of both the active roster and any already locked next term.
func ReadRanking(ctx context.Context, s core.StateReader) ([]Ranked, error) {
	return readRanking(ctx, view.New(s))
}

func readRanking(ctx context.Context, st getter) ([]Ranked, error) {
	data, ok, err := st.Get(ctx, rankingKey)
	if err != nil {
		return nil, err
	}
	rows := []Ranked{}
	if ok {
		if err := wirecodec.Unmarshal(data, &rows); err != nil {
			return nil, fmt.Errorf("corrupt election ranking: %w", err)
		}
	}
	return rows, nil
}

func compareRank(a, b Ranked) int {
	if cmp := b.Stake.Cmp(a.Stake); cmp != 0 {
		return cmp
	}
	return bytes.Compare(a.Candidate[:], b.Candidate[:])
}

func candidateRank(ctx context.Context, st getter, c asset.Address) (Ranked, error) {
	cs, ok, err := readCandidate(ctx, st, c)
	if err != nil {
		return Ranked{}, err
	}
	if !ok {
		return Ranked{}, fmt.Errorf("missing election candidate %x", c)
	}
	row := Ranked{Candidate: c, Member: cs.Member}
	if cs.Resigned != 0 {
		return row, nil
	}
	v, err := readVault(ctx, st, c)
	if err != nil {
		return Ranked{}, err
	}
	row.Stake, err = v.Effective()
	return row, err
}

// Only one candidate changed. All outsiders were behind the old cutoff,
// so a single best outsider suffices even when the former leader resigns.
func (e *Engine) updateRanking(ctx context.Context, st store, c asset.Address) error {
	rows, err := readRanking(ctx, st)
	if err != nil {
		return err
	}
	next, err := candidateRank(ctx, st, c)
	if err != nil {
		return err
	}
	// The first N are electable, followed by at most N reserves.
	limit := 2 * int(e.election().Seats)
	i := slices.IndexFunc(rows, func(r Ranked) bool { return r.Candidate == c })
	if i < 0 {
		if next.Stake.IsZero() || len(rows) == limit && compareRank(next, rows[limit-1]) >= 0 {
			return nil
		}
	} else {
		if next.Stake == rows[i].Stake {
			return nil
		}
		if len(rows) == limit && compareRank(next, rows[limit-1]) > 0 {
			listed := make(map[asset.Address]bool, len(rows))
			for _, r := range rows {
				listed[r.Candidate] = true
			}
			candidates, err := readCandidates(ctx, st)
			if err != nil {
				return err
			}
			for _, addr := range candidates {
				if listed[addr] {
					continue
				}
				alt, err := candidateRank(ctx, st, addr)
				if err != nil {
					return err
				}
				if !alt.Stake.IsZero() && compareRank(alt, next) < 0 {
					next = alt
				}
			}
		}
		rows = slices.Delete(rows, i, i+1)
	}
	if !next.Stake.IsZero() {
		pos, _ := slices.BinarySearchFunc(rows, next, compareRank)
		rows = slices.Insert(rows, pos, next)
		if len(rows) > limit {
			rows = rows[:limit]
		}
	}
	data, err := wirecodec.Marshal(rows)
	if err != nil {
		return err
	}
	return st.Set(ctx, rankingKey, data)
}
