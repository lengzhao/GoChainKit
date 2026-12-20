package system

import (
	"context"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// Election queries served by the account API (api/http/account) when the
// engine has elections enabled; values marshal to JSON.

// CandidateView is one candidate with its vault.
type CandidateView struct {
	Address assetcap.Address `json:"address"`
	CandidateState
	Vault     Vault           `json:"vault"`
	Effective assetcap.Amount `json:"effective"` // V
	SelfStake assetcap.Amount `json:"selfStake"`
}

// ElectionView is a shard's election state at one block.
type ElectionView struct {
	Reserves   []Ranked          `json:"reserves"`
	TopN       []Ranked          `json:"topN"`
	Config     ElectionConfig    `json:"config"`
	Governed   shardcap.Governed `json:"governed"`
	Candidates []CandidateView   `json:"candidates"`
	VaultTotal assetcap.Amount   `json:"vaultTotal"`
	Flow       ElectionFlow      `json:"flow"`
	// Supply is the shard's cumulative cross-shard and fee flow: with Flow,
	// Σ balances + VaultTotal + Burned + Out − In − Rewarded + Slashed sums
	// to the genesis allocations over all shards.
	Supply Supply `json:"supply"`
}

// ElectionEnabled reports whether this engine runs elections.
func (e *Engine) ElectionEnabled() bool { return e.election() != nil }

// Election returns the shard's election state.
func (e *Engine) Election(ctx context.Context, s core.StateReader) (any, error) {
	return e.electionView(ctx, readFrame{view.New(s), Election, &readMeter{limit: QueryBudget}})
}
func (e *Engine) electionView(ctx context.Context, st readFrame) (any, error) {
	out := ElectionView{Config: *e.election()}
	var err error
	rows, err := readRanking(ctx, st)
	if err != nil {
		return nil, err
	}
	n := min(len(rows), int(out.Config.Seats))
	out.TopN, out.Reserves = rows[:n:n], rows[n:]
	if out.Governed, err = st.roster(ctx); err != nil {
		return nil, err
	}
	cands, err := readCandidates(ctx, st)
	if err != nil {
		return nil, err
	}
	for _, c := range cands {
		cs, _, err := readCandidate(ctx, st, c)
		if err != nil {
			return nil, err
		}
		v := CandidateView{Address: c, CandidateState: cs}
		if v.Vault, err = readVault(ctx, st, c); err != nil {
			return nil, err
		}
		if v.Effective, err = v.Vault.Effective(); err != nil {
			return nil, err
		}
		own, err := readShares(ctx, st, holdingKey(c, c))
		if err != nil {
			return nil, err
		}
		bond, err := out.Config.bondShares()
		if err != nil {
			return nil, err
		}
		if own.Cmp(bond) > 0 {
			own = bond
		}
		if v.SelfStake, err = v.Vault.Value(own); err != nil {
			return nil, err
		}
		out.Candidates = append(out.Candidates, v)
	}
	if out.VaultTotal, err = readAmount(ctx, st, vaultTotalKey); err != nil {
		return nil, err
	}
	if out.Flow, err = readFlow(ctx, st); err != nil {
		return nil, err
	}
	out.Supply, err = st.supply(ctx)
	return out, err
}

// ElectionTerm returns term n's snapshot.
func (e *Engine) ElectionTerm(ctx context.Context, s core.StateReader, n uint64) (any, bool, error) {
	return ReadTerm(ctx, s, n)
}

// ElectionHolding returns owner's position in candidate c's vault.
func (e *Engine) ElectionHolding(ctx context.Context, s core.StateReader, c, owner assetcap.Address) (any, error) {
	return ReadHolding(ctx, s, c, owner)
}
