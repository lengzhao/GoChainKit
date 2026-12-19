package checks

import "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/command"

func Register(r command.Registry) {
	r.Add("modes", runModes)
	r.Add("isolation", runIsolation)
	r.Add("signers", runSigners)
}
