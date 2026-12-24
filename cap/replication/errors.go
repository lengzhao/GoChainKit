package replication

import "github.com/lengzhao/GoChainKit/core"

// OnlyExpected accepts a nonempty error tree if every cause is expected.
// Local service faults and committed outcomes are never benign, even when
// their cause alone would be expected. Transaction dispositions are atomic.
func OnlyExpected(e error, leaf func(error) bool) bool {
	if e == nil {
		return false
	}
	switch v := e.(type) {
	case *core.CommittedError, *LocalServiceError:
		return false
	case *core.TransactionError:
		return leaf(e)
	case interface{ Unwrap() []error }:
		children := v.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !OnlyExpected(child, leaf) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return OnlyExpected(v.Unwrap(), leaf)
	}
	return leaf(e)
}

// OnlyMissing distinguishes an absent block or index entry from a miss
// joined with a failure of the underlying read transaction.
func OnlyMissing(err error) bool {
	return OnlyExpected(err, func(e error) bool { return e == core.ErrNotFound })
}
