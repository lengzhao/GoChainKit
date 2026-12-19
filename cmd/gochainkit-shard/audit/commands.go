package audit

import "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/command"

func Register(r command.Registry) {
	r.Add("audit", runAudit)
}
