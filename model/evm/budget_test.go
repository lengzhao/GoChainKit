package evm

import (
	"context"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/lengzhao/GoChainKit/core"
)

func TestNativeSnapshotBudgetRoundTrip(t *testing.T) {
	m, err := newStateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m.state.SetBalance(common.HexToAddress("0x1000000000000000000000000000000000000001"), uint256.NewInt(7), tracing.BalanceIncreaseGenesisBalance)
	entries, err := m.commit(context.Background(), params.Rules{}, 0)
	m.close()
	if err != nil {
		t.Fatal(err)
	}
	budget := 0
	for k, v := range entries {
		if strings.HasPrefix(k, dbPrefix) {
			budget += len(k) - len(dbPrefix) + len(v)
		}
	}
	if budget == 0 {
		t.Fatal("no native state data")
	}
	restored, err := newStateSessionWithLimit(context.Background(), core.NewMapState(entries, ""), budget)
	if err != nil {
		t.Fatalf("snapshot exported at its native byte budget cannot be restored: %v", err)
	}
	roundTrip, err := restored.commitWithLimit(context.Background(), params.Rules{}, 0, budget)
	restored.close()
	if err != nil || string(roundTrip[rootKey]) != string(entries[rootKey]) {
		t.Fatalf("boundary export: %v", err)
	}
	if rejected, err := newStateSessionWithLimit(context.Background(), core.NewMapState(entries, ""), budget-1); err == nil {
		rejected.close()
		t.Fatal("oversized native snapshot restored")
	}
	restored, err = newStateSession(context.Background(), core.NewMapState(entries, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.close()
	if _, err = restored.commitWithLimit(context.Background(), params.Rules{}, 0, budget-1); err == nil {
		t.Fatal("oversized native snapshot exported")
	}
}
