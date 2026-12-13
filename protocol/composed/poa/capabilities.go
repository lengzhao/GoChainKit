package poa

import "github.com/lengzhao/GoChainKit/cap/capability"

func (s *Sealer) Capabilities() []capability.Entry {
	return []capability.Entry{capability.Optional("observer", "AuthorityObserver", s.deps.Observer)}
}
