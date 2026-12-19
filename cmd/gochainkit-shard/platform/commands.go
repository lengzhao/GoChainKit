package platform

import "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/command"

func Register(r command.Registry) {
	r.Add("init", runInit)
	r.Add("keygen", runKeygen)
	r.Add("config", runConfig)
	r.Add("create", runCreate)
	r.Add("expand", runExpand)
	r.Add("registry", runRegistry)
}
