package consensus

import "github.com/lengzhao/GoChainKit/cap/capability"

func (p *powConsensus) Capabilities() []capability.Entry {
	return []capability.Entry{capability.Optional("observer", "WorkObserver", p.Observer)}
}
