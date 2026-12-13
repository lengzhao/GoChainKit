package mempool

import "github.com/lengzhao/GoChainKit/cap/capability"

func (p *pool) Capabilities() []capability.Entry {
	return []capability.Entry{
		capability.Check("protocol/ledger", "AdmissionChecker", p.checker != nil && p.ledger != nil, p.admissionConfigured, "stateful admission unavailable; stateless validation only"),
		capability.Optional("observer", "MempoolObserver", p.observer),
	}
}
