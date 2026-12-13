package replication

import (
	"context"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/core"
	"testing"
)

type plainReportPool struct{ core.Mempool }
type executableReportPool struct{ core.Mempool }

func (executableReportPool) Executable(context.Context) ([]core.Transaction, error) {
	panic("report must not execute pool")
}
func TestGossipFallbackReport(t *testing.T) {
	for _, tc := range []struct {
		pool   core.Mempool
		status capability.Status
	}{{plainReportPool{}, capability.Degraded}, {executableReportPool{}, capability.Enabled}} {
		p := &chainSync{SyncDeps: SyncDeps{Pool: tc.pool}}
		got := p.Capabilities()
		if len(got) != 2 || got[0].Status != tc.status || got[1].Status != capability.Disabled {
			t.Fatal(got)
		}
	}
}
