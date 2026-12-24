package shard_test

import (
	_ "github.com/lengzhao/GoChainKit/protocol/composed/c1"
	_ "github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/shard/accountpoa"
	_ "github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("shard/profile/test-custom", func() (*shard.Profile, error) {
		p := accountpoa.NewProfile()
		p.Plugins.Selector = "test/selector"
		p.Plugins.Hub = "test/hub"
		base := p.Policy
		p.Policy = func(m *shard.Manifest) shard.NodePolicy {
			policy := base(m)
			policy.PerSender = 19
			return policy
		}
		return p, nil
	})
}
