package storage

import (
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/core"
)

func (s *KVStore) Capabilities() []capability.Entry {
	_, ok := s.p.(core.TrustedDecoder)
	return []capability.Entry{
		capability.Check("protocol", "TrustedDecoder", ok, true, "trusted local reads use full validation"),
		capability.Optional("observer", "StorageObserver", s.observer),
	}
}
func (s *MemoryStore) Capabilities() []capability.Entry { return s.kv.Capabilities() }
