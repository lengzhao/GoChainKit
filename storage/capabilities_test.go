package storage

import (
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/core"
	"testing"
)

type plainReportProtocol struct{ core.LedgerProtocol }
type trustedReportProtocol struct{ core.LedgerProtocol }

func (trustedReportProtocol) DecodeTrustedBlock([]byte) (core.Block, error) {
	panic("report must not decode")
}
func (trustedReportProtocol) DecodeTrustedTransaction([]byte) (core.Transaction, error) {
	panic("report must not decode")
}
func TestTrustedDecodeFallbackReport(t *testing.T) {
	for _, tc := range []struct {
		p      core.LedgerProtocol
		status capability.Status
	}{{plainReportProtocol{}, capability.Degraded}, {trustedReportProtocol{}, capability.Enabled}} {
		s := &KVStore{p: tc.p}
		got := s.Capabilities()
		if len(got) != 2 || got[0].Status != tc.status || got[1].Status != capability.Disabled {
			t.Fatal(got)
		}
	}
}
