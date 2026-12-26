package batchbft

import (
	"cmp"
	"context"
	"slices"

	"github.com/lengzhao/GoChainKit/core"
)

// Sign reserves an exact position and value before calling the key. Only an
// unfinished matching intent can be resumed. Retrieve completed votes via Signed.
func (j *Journal) Sign(ctx context.Context, pos Position, value core.ID) (Vote, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	v := Vote{Ballot: Ballot{pos, j.member, value}}
	if j.state.Pending.Phase == 0 || j.state.Pending != v.Ballot {
		if _, err := j.append(ctx, event{Kind: "reserve", Vote: v}); err != nil {
			return Vote{}, err
		}
	}
	return j.append(ctx, event{Kind: "signed", Vote: v})
}

func (j *Journal) Receive(ctx context.Context, v Vote) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.append(ctx, event{Kind: "receive", Vote: v})
	return err
}

// Accept persists a complete certificate in a single transaction.
func (j *Journal) Accept(ctx context.Context, p Proof) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.append(ctx, event{Kind: "proof", Proof: p})
	return err
}

// Expire is called by the external timer after precommit participation.
func (j *Journal) Expire(ctx context.Context, round uint64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.append(ctx, event{Kind: "expire", Round: round})
	return err
}

func (j *Journal) SaveHistory(ctx context.Context, id core.ID, body []byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.append(ctx, event{Kind: "history", Value: id, Body: string(body)})
	return err
}

// Install records local completion only. It does not mutate the ledger.
func (j *Journal) Install(ctx context.Context, id core.ID) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.append(ctx, event{Kind: "install", Value: id})
	return err
}

func (j *Journal) Status() (Status, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed {
		return Status{}, ErrRecover
	}
	if j.state.Conflict.Value != "" {
		return j.state.Status, ErrConflict
	}
	return j.state.Status, nil
}

func (j *Journal) History(id core.ID) ([]byte, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed {
		return nil, false
	}
	h, ok := j.state.histories[id]
	return []byte(h.body), ok
}

func (j *Journal) Signed() []Vote {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed {
		return nil
	}
	return slices.Clone(j.state.signed)
}

// Votes returns original votes, including equivocations, for retransmission.
func (j *Journal) Votes(pos Position) []Vote {
	j.mu.Lock()
	defer j.mu.Unlock()
	r := j.state.rows[pos]
	if j.failed || r == nil {
		return nil
	}
	var votes []Vote
	for _, values := range r.byMember {
		for _, v := range values {
			votes = append(votes, v)
		}
	}
	slices.SortFunc(votes, func(a, b Vote) int {
		if a.Member != b.Member {
			return cmp.Compare(a.Member, b.Member)
		}
		return cmp.Compare(a.Value, b.Value)
	})
	return votes
}

func (j *Journal) Proof(pos Position, value core.ID) Proof {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed || pos.Phase != Prevote && (pos.Phase != Precommit || value == "") {
		return nil
	}
	return j.state.rows[pos].proof(value)
}
