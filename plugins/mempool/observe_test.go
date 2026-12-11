package mempool

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
)

type poolRecorder struct {
	mu      sync.Mutex
	reasons []string
}

func (r *poolRecorder) MempoolRejected(reason string) {
	r.mu.Lock()
	r.reasons = append(r.reasons, reason)
	r.mu.Unlock()
}

func TestAddReportsRejections(t *testing.T) {
	ctx := context.Background()
	rec := &poolRecorder{}
	p, err := NewMemory(MemoryConfig{MaxTransactions: 1, MaxBytes: 4096}, Deps{Protocol: testprotocol.New("observed"), Observer: rec})
	if err != nil {
		t.Fatal(err)
	}
	tx := testprotocol.Tx{Label: "a"}
	if err = p.Add(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err = p.Add(ctx, tx); err != nil { // duplicate is accepted silently
		t.Fatal(err)
	}
	if err = p.Add(ctx, testprotocol.Tx{Label: "b"}); !errors.Is(err, core.ErrFull) {
		t.Fatal(err)
	}
	if err = p.Add(ctx, nil); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = p.Add(canceled, testprotocol.Tx{Label: "c"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if want := []string{observe.MempoolFull, observe.MempoolInvalid}; !slices.Equal(rec.reasons, want) {
		t.Fatalf("reasons %v want %v", rec.reasons, want)
	}
}
