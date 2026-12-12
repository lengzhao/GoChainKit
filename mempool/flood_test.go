package mempool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
)

func TestConcurrentFloodRespectsCapacityAndRecovers(t *testing.T) {
	const limit = 16
	ctx := context.Background()
	p, err := NewMemory(MemoryConfig{MaxTransactions: limit, MaxBytes: 1 << 20}, Deps{Protocol: testprotocol.New("flood")})
	if err != nil {
		t.Fatal(err)
	}
	var full atomic.Int64
	var wg sync.WaitGroup
	for i := range 256 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := p.Add(ctx, testprotocol.Tx{Label: fmt.Sprintf("tx-%d", i)})
			if errors.Is(err, core.ErrFull) {
				full.Add(1)
			} else if err != nil {
				t.Errorf("add: %v", err)
			}
		}(i)
	}
	wg.Wait()
	txs, err := p.Candidates(ctx)
	if err != nil || len(txs) != limit || full.Load() != 256-limit {
		t.Fatalf("candidates=%d full=%d err=%v", len(txs), full.Load(), err)
	}
	ids := make([]core.ID, 0, len(txs))
	for _, tx := range txs {
		ids = append(ids, tx.ID())
	}
	if err := p.Remove(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if err := p.Add(ctx, testprotocol.Tx{Label: "after-flood"}); err != nil {
		t.Fatalf("pool did not recover: %v", err)
	}
}
