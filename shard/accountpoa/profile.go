// Package accountpoa registers the default account profile.
package accountpoa

import (
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/shard/account"
	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("shard/profile/"+shard.DefaultProfile, func() (*shard.Profile, error) { return NewProfile(), nil })
}

func NewProfile() *shard.Profile { return account.Assembly{}.NewProfile() }
