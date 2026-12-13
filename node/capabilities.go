package node

import "github.com/lengzhao/GoChainKit/cap/capability"

func (c *Coordinator) Capabilities() []capability.Entry {
	return []capability.Entry{capability.Optional("observer", "ChainObserver", c.deps.Observer)}
}
