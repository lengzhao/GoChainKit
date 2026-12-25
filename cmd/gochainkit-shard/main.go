package main

import (
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/audit"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/command"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/gateway"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/platform"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/c1"
	_ "github.com/lengzhao/GoChainKit/shard/accountc1"
	_ "github.com/lengzhao/GoChainKit/shard/accountpoa"
)

func commands() command.Registry {
	r := command.Registry{}
	platform.Register(r)
	gateway.Register(r)
	audit.Register(r)
	return r
}
func main() { commands().Main() }
