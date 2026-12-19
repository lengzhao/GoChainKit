package replication

import (
	"time"

	"github.com/lengzhao/GoChainKit/core"
)

// ResendAfter is how long a pooled transaction is not offered again to a peer
// that already sent or received it.
const ResendAfter = 10 * time.Second

// knownTransactions tracks sent and received IDs per peer under chainSync.mu.
// Expiration allows retries after a peer drops an entry or restarts.
type knownTransactions struct {
	peers map[string]map[core.ID]time.Time
}

func (p *knownTransactions) contains(peer string, id core.ID) bool {
	at, ok := p.peers[peer][id]
	return ok && time.Since(at) < ResendAfter
}
func (p *knownTransactions) mark(peer string, id core.ID) {
	if p.peers == nil {
		p.peers = map[string]map[core.ID]time.Time{}
	}
	set := p.peers[peer]
	if set == nil {
		set = map[core.ID]time.Time{}
		p.peers[peer] = set
	}
	set[id] = time.Now()
}

// prune keeps only IDs still offered by the local pool, bounding each
// set by the pool size.
func (p *knownTransactions) prune(peer string, pooled []core.Transaction) {
	set := p.peers[peer]
	if len(set) == 0 {
		return
	}
	live := make(map[core.ID]time.Time, len(pooled))
	for _, tx := range pooled {
		if at, ok := set[tx.ID()]; ok {
			live[tx.ID()] = at
		}
	}
	p.peers[peer] = live
}

// forgetPeers drops state of peers that are no longer connected, so a
// reconnecting (e.g. restarted, empty-pool) peer is served the pool again.
func (p *knownTransactions) forgetPeers(peers []string) {
	connected := make(map[string]bool, len(peers))
	for _, peer := range peers {
		connected[peer] = true
	}
	for peer := range p.peers {
		if !connected[peer] {
			delete(p.peers, peer)
		}
	}
}
