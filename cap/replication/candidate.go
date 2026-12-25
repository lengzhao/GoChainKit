package replication

import "context"

// CandidateBudget charges a trial history against the authenticated peer quota.
type CandidateBudget interface {
	ReserveCandidate(context.Context, int) error
}
