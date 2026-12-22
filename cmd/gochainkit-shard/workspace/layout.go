package workspace

import assetcap "github.com/lengzhao/GoChainKit/cap/asset"

// Layout is network.json: where every generated node lives and listens.
type Layout struct {
	PlatformID string        `json:"platformId"`
	Manifest   string        `json:"manifest"`
	Shards     []ShardLayout `json:"shards"`
	// Locals is the number of members per shard (the last ones) running
	// local verification; the others are full nodes. FollowP2P/FollowAPI are
	// the follow port bases and NextFollow the next free offset: a followed
	// shard keeps its ports when the platform grows (expand).
	Locals     int `json:"localMembers,omitempty"`
	FollowP2P  int `json:"followP2pPort,omitempty"`
	FollowAPI  int `json:"followApiPort,omitempty"`
	NextFollow int `json:"nextFollow,omitempty"`
	// ExpandPort is the first expansion port and NextExpand the next free
	// block: full node n listens for the k-th shard registered at run time
	// on P2P port base + 2·ExpandStride·n + k and API port
	// base + 2·ExpandStride·n + ExpandStride + k (shard.Expand).
	ExpandPort int `json:"expandPort,omitempty"`
	NextExpand int `json:"nextExpand,omitempty"`
}

// ExpandStride bounds the shards a network can register at run time.
const ExpandStride = 100

type ShardLayout struct {
	ID      uint64       `json:"id"`
	Network string       `json:"network"`
	Faucet  Faucet       `json:"faucet"`
	Nodes   []NodeLayout `json:"nodes"`
}

// Faucet lists a shard's funded test accounts (all keys in one keystore).
type Faucet struct {
	Keystore string          `json:"keystore"`
	Amount   assetcap.Amount `json:"amount"` // genesis balance of each account
	Accounts []Account       `json:"accounts"`
}
type Account struct {
	Key     string `json:"key"`
	Address string `json:"address"`
}
type NodeLayout struct {
	Member    string `json:"member"`
	PeerID    string `json:"peerId"`
	P2P       string `json:"p2p"`
	API       string `json:"api"`
	Directory string `json:"directory"`
	Config    string `json:"config"`
	// Verify is the node's verification mode; Follow lists where a full
	// node serves the other shards it executes, including inherited signing duties.
	Verify string         `json:"verify,omitempty"`
	Follow []FollowLayout `json:"follow,omitempty"`
	// Expand holds a full node's expansion bases (P2P multiaddr, API URL).
	Expand *FollowLayout `json:"expand,omitempty"`
}

// FollowLayout is one followed shard of a full-verification node.
type FollowLayout struct {
	Shard uint64 `json:"shard"`
	P2P   string `json:"p2p"`
	API   string `json:"api"`
}

func (l *Layout) Shard(id uint64) *ShardLayout {
	for i := range l.Shards {
		if l.Shards[i].ID == id {
			return &l.Shards[i]
		}
	}
	return nil
}

// APIs includes expansion listeners when a shard has no dedicated processes.
func (l *Layout) APIs(id uint64) []string {
	var urls []string
	if s := l.Shard(id); s != nil {
		for _, n := range s.Nodes {
			urls = append(urls, n.API)
		}
	}
	if len(urls) > 0 {
		return urls
	}
	for _, s := range l.Shards {
		for _, n := range s.Nodes {
			for _, f := range n.Follow {
				if f.Shard == id {
					urls = append(urls, f.API)
				}
			}
		}
	}
	return urls
}
