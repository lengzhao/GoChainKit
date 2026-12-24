package replication

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

func TestOnlyMissing(t *testing.T) {
	miss := fmt.Errorf("index: %w", errors.Join(core.ErrNotFound, fmt.Errorf("block: %w", core.ErrNotFound)))
	if !OnlyMissing(miss) || OnlyMissing(nil) {
		t.Fatal("expected a nonempty tree of misses")
	}
	for _, other := range []error{
		errors.New("I/O failure"), context.Canceled, core.ErrAlreadyCommitted,
		&LocalServiceError{Cause: core.ErrNotFound},
		&core.CommittedError{Cause: core.ErrNotFound},
		&core.TransactionError{Cause: core.ErrNotFound, Disposition: core.TransactionRejected},
	} {
		if OnlyMissing(fmt.Errorf("view: %w", errors.Join(miss, other))) {
			t.Errorf("treated %T as a clean miss", other)
		}
	}
}
