// Package policy ranks immutable pool metadata without access to pool state.
package policy

import (
	"time"

	"github.com/lengzhao/GoChainKit/core"
)

type Entry struct {
	ID     core.ID
	Sender string
	Bytes  int
	Gap    uint64
}

// Policy methods run under the pool lock. Implementations must be pure,
// nonblocking and provide stable strict weak orderings. Negative sorts first.
type Policy interface {
	Eviction(a, b Entry) int
	Candidate(a, b Entry) int
	Expired(e Entry, age time.Duration) bool
}
