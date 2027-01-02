package replication

import (
	"context"
	"fmt"

	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
)

func (p *chainSync) syncPeer(ctx context.Context, peer string, cursor []byte) ([]byte, error) {
	req, e := p.peerRequest(ctx, peer, cursor)
	if e != nil {
		return cursor, e
	}
	raw, e := wirecodec.Marshal(req)
	if e != nil {
		return cursor, e
	}
	raw, e = p.Router.Request(ctx, peer, SyncRoute, raw)
	if e != nil {
		return cursor, e
	}
	var resp syncMessage
	if e = wirecodec.Unmarshal(raw, &resp); e != nil {
		return cursor, e
	}
	if resp.Descriptor != p.Rules.Protocol() {
		return cursor, fmt.Errorf("incompatible protocol")
	}
	if resp.Height == nil {
		return cursor, fmt.Errorf("sync response missing height")
	}
	if !pageFits(resp) {
		return cursor, fmt.Errorf("oversized block page")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Observer != nil {
		if p.peerHeights == nil {
			p.peerHeights = map[string]uint64{}
		}
		p.peerHeights[peer] = *resp.Height
	}
	for _, v := range resp.Blocks {
		b, e := p.Rules.DecodeBlock(v)
		if e != nil {
			return cursor, e
		}
		if e = p.Importer.Import(replicationcap.WithPeer(ctx, peer), b, nil); e != nil && !onlyExpected(e, func(e error) bool { return e == core.ErrAlreadyCommitted }) {
			// If the side parent was pruned, retry from our canonical
			// locators instead of requesting the same orphan forever.
			if onlyExpected(e, func(err error) bool { return err == core.ErrNotFound }) {
				return nil, e
			}
			return cursor, e
		}
		cursor = []byte(b.ID())
	}
	return cursor, p.receiveTransactions(ctx, peer, resp.Transactions)
}

// peerRequest snapshots the request under mu. Encoding and network I/O
// must not hold the lock required by incoming requests.
func (p *chainSync) peerRequest(ctx context.Context, peer string, cursor []byte) (syncMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	req := p.message()
	req.Cursor = cursor
	chain, err := p.canonical(ctx)
	if err != nil {
		return req, err
	}
	req.Locator, err = p.chain.locatorFor(ctx, chain)
	if err != nil {
		return req, p.anchorError(ctx, chain.tip(), err)
	}
	req.Transactions, err = p.pendingBytes(ctx, peer, syncRequestBytes)
	return req, localService(err)
}
