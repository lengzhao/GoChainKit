package accountwallet

import (
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/model/system"
)

// SystemState is advisory for forms. Execution independently checks the signed quote and permissions.
type SystemState struct {
	Shard                                  uint64
	Governor, Sender                       asset.Address
	Fee                                    asset.Amount
	Election, Publication, Cross, Transfer bool
}

func ReadSystemState(shard uint64, get func(path string, out any) error) SystemState {
	s := SystemState{Shard: shard}
	var network struct{ Shards []query.ShardStatus }
	if get("", &network) == nil {
		for _, sh := range network.Shards {
			if !sh.Reachable {
				continue
			}
			if sh.ID == shard {
				s.Publication = sh.Publication != nil
				s.Transfer = sh.ID == system.RootShard || sh.SPCTransfers
			} else {
				s.Cross = true
			}
		}
	}
	if shard == system.RootShard {
		var p struct{ Result system.GovernanceParameters }
		if get(fmt.Sprintf("/%d/system/%x/GetParameters", shard, system.Governance.Address()), &p) == nil {
			s.Fee = p.Result.CreateFee
			s.Governor = p.Result.Governor
		}
	}
	var election struct{ At string }
	s.Election = get(fmt.Sprintf("/%d/system/%x/GetTopN", shard, system.Election.Address()), &election) == nil && len(election.At) == 64
	return s
}

func (s SystemState) Reason(f SystemFunction) string {
	if f.RootOnly && s.Shard != system.RootShard {
		return "仅根片可用"
	}
	if f.RootOnly && s.Fee.IsZero() {
		return "根片管理未启用或暂不可用"
	}
	switch f.Requires {
	case "governor":
		if s.Governor == (asset.Address{}) {
			return "治理未启用"
		}
		if s.Sender != s.Governor {
			return "需要治理账户"
		}
	case "election":
		if !s.Election {
			return "选举未启用或暂不可用"
		}
	case "publication":
		if !s.Publication {
			return "源码发布未启用或暂不可用"
		}
	case "transfer":
		if !s.Transfer {
			return "本片未启用 SPC 转账"
		}
	case "cross":
		if !s.Cross {
			return "暂无可用目标分片"
		}
	}
	return ""
}
