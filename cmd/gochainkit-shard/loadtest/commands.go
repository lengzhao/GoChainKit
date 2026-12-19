package loadtest

import "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/command"

func Register(r command.Registry) {
	r.Add("probe", runProbe)
	r.Add("bench", runBench)
}
