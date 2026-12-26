package platform

import (
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/protocol/composed/batchbft"
	"github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/pluginkit/build"
)

// Only public interfaces cross this wrapper. The underlying instance is
// the real protocol and ledger selected by the generated node graph.
type protocolWrapper struct {
	batchbft.BatchProtocol
	verifier chain.DecisionVerifier
	calls    int
}

func (p *protocolWrapper) DecisionVerifier() chain.DecisionVerifier { p.calls++; return p.verifier }

func checkBatchBFTWrapper(t *testing.T, result *build.Result, prefix string, p batchbft.BatchProtocol) {
	t.Helper()
	ledger, err := build.RequireByID[interface {
		batchbft.CandidateLedger
		FreshLedger() bool
	}](result, "ledger", prefix+"ledger")
	if err != nil {
		t.Fatal(err)
	}
	importer, err := build.RequireByID[batchbft.BlockInstaller](result, "importer", prefix+"importer")
	if err != nil {
		t.Fatal(err)
	}
	peers, err := build.RequireByID[network.PeerView](result, "network", prefix+"network")
	if err != nil {
		t.Fatal(err)
	}
	router, err := build.RequireByID[batchbft.ExchangeRouter](result, "router", prefix+"router")
	if err != nil {
		t.Fatal(err)
	}
	rules, ok := p.DecisionVerifier().(batchbft.BatchRules)
	if !ok {
		t.Fatal("missing batch rules")
	}
	w := &protocolWrapper{BatchProtocol: p, verifier: struct{ batchbft.BatchRules }{rules}}
	deps := batchbft.HostDeps{Protocol: w, Ledger: ledger, Importer: importer, Journal: backend.NewMemory(), Peers: peers, Router: router}
	h, err := batchbft.NewHost(struct{}{}, deps)
	if err != nil || h.LedgerID() != ledger.LedgerID() || w.calls != 1 {
		t.Fatalf("wrapper binding: %v, calls %d", err, w.calls)
	}
	w.verifier = struct{ chain.DecisionVerifier }{rules}
	if _, err = batchbft.NewHost(struct{}{}, deps); err == nil || !strings.Contains(err.Error(), "lacks BatchBFT rules") {
		t.Fatalf("narrow verifier: %v", err)
	}
}
