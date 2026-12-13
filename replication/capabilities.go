package replication

import (
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/core"
)

func (p *chainSync) Capabilities() []capability.Entry {
	_, ok := p.Pool.(core.ExecutableMempool)
	return []capability.Entry{
		capability.Check("pool", "ExecutableMempool", ok, true, "gossip uses all candidates, including deferred transactions"),
		capability.Optional("observer", "SyncObserver", p.Observer),
	}
}
func (p *branchImporter) Capabilities() []capability.Entry {
	return []capability.Entry{capability.Optional("observer", "ChainObserver", p.Observer)}
}
