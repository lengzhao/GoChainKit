package main

import (
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard-test/checks"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard-test/loadtest"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/command"
	_ "github.com/lengzhao/GoChainKit/shard/accountbatchbft"
	_ "github.com/lengzhao/GoChainKit/shard/accountpoa"
)

func commands() command.Registry {
	r := command.Registry{}
	checks.Register(r)
	loadtest.Register(r)
	return r
}
func main() { commands().Main() }
