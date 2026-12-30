// Package accountpoa registers the default account profile.
package accountpoa

import (
	"fmt"

	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/shard/account"
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("shard/profile/"+shard.DefaultProfile, func() (*shard.Profile, error) { return NewProfile(), nil })
}

func NewProfile() *shard.Profile {
	p := account.Assembly{}.NewProfile()
	// A dynamic server registers before its ledger opens. Keep prefetch waiting until Join.
	p.HubConfig = func(verify string) (any, error) {
		return map[string]any{"requireJoined": verify == shard.VerifyFull}, nil
	}
	p.Validate = func(m *shard.Manifest) error {
		if m.CheckpointSlots != 0 {
			return fmt.Errorf("profile does not accept checkpointSlots")
		}
		return account.ValidatePoAPublicity(len(m.Shards[0].Members), m.Management.PublicitySlots)
	}
	return p
}
