package utxo

import (
	"context"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
	"testing"
)

type scanGuard struct {
	core.StateReader
	scans int
}

func (s *scanGuard) Scan(ctx context.Context, prefix []byte, fn func([]byte, []byte) error) error {
	if string(prefix) == outputPrefix {
		panic("full output scan")
	}
	return s.StateReader.Scan(ctx, prefix, func(k, v []byte) error { s.scans++; return fn(k, v) })
}
func TestCoinsUsesOwnerIndex(t *testing.T) {
	ctx := context.Background()
	owner := assetcap.Address{1}
	e, _ := New(Config{Network: "index", Allocations: []assetcap.Allocation{{Address: owner, Amount: 3}, {Address: assetcap.Address{2}, Amount: 4}}})
	state, _ := e.Genesis(ctx)
	reader := &scanGuard{StateReader: modeltest.Reader(state)}
	coins, err := e.Coins(ctx, reader, owner, 0)
	if err != nil || len(coins) != 1 || coins[0].Amount != 3 || reader.scans != 1 {
		t.Fatalf("coins=%v scans=%d err=%v", coins, reader.scans, err)
	}
}
