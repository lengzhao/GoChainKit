package shard_test

import (
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/shard/accountpoa"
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
