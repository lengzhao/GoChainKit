package mempool

import (
	"context"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
	"testing"
)

type reportLedger struct {
	core.LedgerReader
	owner *core.LedgerIdentity
	p     core.ProtocolDescriptor
}

func (l reportLedger) LedgerID() *core.LedgerIdentity    { return l.owner }
func (l reportLedger) Protocol() core.ProtocolDescriptor { return l.p }
func TestAdmissionCapabilityReflectsActualPrerequisites(t *testing.T) {
	p := testprotocol.New("report")
	for _, ledger := range []core.LedgerReader{nil, reportLedger{owner: core.NewLedgerIdentity(), p: p.Protocol()}} {
		pool, err := NewMemory(MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, Deps{Protocol: p, Ledger: ledger})
		if err != nil {
			t.Fatal(err)
		}
		got := pool.(capability.Reporter).Capabilities()[0]
		want := capability.Disabled
		if ledger != nil {
			want = capability.Degraded
		}
		if got.Status != want || got.Capability != "AdmissionChecker" {
			t.Fatal(got)
		}
	}
}

type admissionProtocol struct{ core.TransactionProtocol }

func (admissionProtocol) CheckAdmission(context.Context, core.ChainStore, core.Block, core.StateReader, core.Transaction) (core.Admission, error) {
	return core.Admission{}, nil
}
func TestAdmissionEnabledAndLedgerRequired(t *testing.T) {
	p := admissionProtocol{testprotocol.New("report-enabled")}
	for _, ledger := range []core.LedgerReader{nil, reportLedger{owner: core.NewLedgerIdentity(), p: p.Protocol()}} {
		pool, err := NewMemory(MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, Deps{Protocol: p, Ledger: ledger})
		if err != nil {
			t.Fatal(err)
		}
		got := pool.(capability.Reporter).Capabilities()[0]
		want := capability.Disabled
		if ledger != nil {
			want = capability.Enabled
		}
		if got.Status != want {
			t.Fatal(got)
		}
	}
}
