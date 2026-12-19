package gateway

import "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/command"

func Register(r command.Registry) {
	r.Add("gateway", runGateway)
}
