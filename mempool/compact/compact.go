// Package compact provides size-aware candidate and deferred transaction policies.
package compact

import (
	"cmp"
	"fmt"
	"time"

	"github.com/lengzhao/GoChainKit/mempool/policy"
	"github.com/lengzhao/pluginkit"
)

// Compact favors small candidates and drops the most distant nonce first.
type Compact struct{ MaxAge time.Duration }

func (Compact) Eviction(a, b policy.Entry) int {
	if c := cmp.Compare(b.Gap, a.Gap); c != 0 {
		return c
	}
	return cmp.Compare(b.Bytes, a.Bytes)
}
func (Compact) Candidate(a, b policy.Entry) int { return cmp.Compare(a.Bytes, b.Bytes) }
func (p Compact) Expired(_ policy.Entry, age time.Duration) bool {
	return p.MaxAge > 0 && age >= p.MaxAge
}

type Config struct {
	MaxAge string `json:"maxAge"`
}

func NewCompact(cfg Config, _ struct{}) (policy.Policy, error) {
	var p Compact
	if cfg.MaxAge != "" {
		d, err := time.ParseDuration(cfg.MaxAge)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("mempool/compact: maxAge must be a positive duration")
		}
		p.MaxAge = d
	}
	return p, nil
}
func init() { pluginkit.Register("mempool/compact", NewCompact) }
