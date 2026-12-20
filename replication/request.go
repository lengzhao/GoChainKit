package replication

import (
	"context"
	"errors"
	"fmt"

	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
)

type syncMessage struct {
	Descriptor   core.ProtocolDescriptor
	Cursor       []byte
	Locator      [][]byte
	Blocks       [][]byte
	Transactions [][]byte
	// Height is the responder's canonical height (genesis is 0). Optional and
	// unauthenticated: older peers omit it, and it is used for monitoring only.
	Height *uint64 `json:",omitempty"`
}

func (p *chainSync) message() syncMessage { return syncMessage{Descriptor: p.Rules.Protocol()} }

func (p *chainSync) handle(ctx context.Context, peer string, raw []byte) (out []byte, returnErr error) {
	defer func() {
		var local *replicationcap.LocalServiceError
		if !pureCancellation(returnErr) && errors.As(returnErr, &local) {
			p.reportFatal(local)
		}
	}()
	var req syncMessage
	if e := wirecodec.Unmarshal(raw, &req); e != nil {
		return nil, e
	}
	if req.Descriptor != p.Rules.Protocol() {
		return nil, fmt.Errorf("incompatible protocol")
	}
	if encodedSize(req.Transactions) > syncRequestBytes || len(req.Locator) > 128 {
		return nil, fmt.Errorf("oversized sync request")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if err := p.receiveTransactions(ctx, peer, req.Transactions); err != nil {
		return nil, err
	}
	chain, e := p.canonical(ctx)
	if e != nil {
		return nil, e
	}
	// start is the first ascending position to send: just above the highest
	// shared locator, or above the requester's cursor when it is canonical here.
	start := uint64(0)
	for _, loc := range req.Locator {
		// Most peers already share this tip. No older locator or cursor
		// can improve on it, and there is no need to look up their heights.
		if core.ID(loc) == chain.tip() {
			start = chain.height() + 1
			break
		}
		i, ok, e := chain.position(ctx, core.ID(loc))
		if e != nil {
			return nil, p.anchorError(ctx, chain.tip(), e)
		}
		if ok && i+1 > start {
			start = i + 1
		}
	}
	if start <= chain.height() && len(req.Cursor) > 0 {
		i, ok, e := chain.position(ctx, core.ID(req.Cursor))
		if e != nil {
			return nil, p.anchorError(ctx, chain.tip(), e)
		}
		// Another peer may already have advanced our requester past this cursor.
		if ok && i+1 > start {
			start = i + 1
		}
	}
	resp := p.message()
	height := chain.height()
	resp.Height = &height
	size := 0
	for j := start; j <= height && len(resp.Blocks) < maxPageBlocks; j++ {
		id, e := chain.at(ctx, j)
		if e != nil {
			return nil, p.anchorError(ctx, chain.tip(), e)
		}
		b, e := p.Ledger.Block(ctx, id)
		if e != nil {
			return nil, p.anchorError(ctx, chain.tip(), e)
		}
		v, e := p.Rules.EncodeBlock(b)
		if e != nil {
			return nil, localService(e)
		}
		if len(resp.Blocks) > 0 && size+len(v) > syncPageBytes {
			break
		}
		resp.Blocks = append(resp.Blocks, v)
		size += len(v)
		resp.Cursor = []byte(id)
		if len(v) > syncPageBytes {
			// A block above the page budget travels alone; refusing it
			// would leave every peer behind it forever (shard 12/16).
			break
		}
	}
	if size <= syncPageBytes {
		budget := syncResponseBytes - size
		if resp.Transactions, e = p.pendingBytes(ctx, peer, budget); e != nil {
			return nil, localService(e)
		}
	}
	return wirecodec.Marshal(resp)
}

// A sync page carries up to 32 blocks within syncPageBytes, plus pending
// transactions within syncResponseBytes. A single block larger than the page
// budget is sent alone without transactions: the protocol's DecodeBlock and
// the transport bound its size. Before, such a block was refused with "block
// exceeds sync page budget", so a valid block holding a large contract deploy
// (2.36 MB under a 2 MiB budget) never left its producer and every member that
// included the deploy lost its slot to the others' fill blocks.
const (
	maxPageBlocks     = 32
	syncRequestBytes  = 2 << 20
	syncPageBytes     = 2 << 20
	syncResponseBytes = 11 << 18
)

func pageFits(m syncMessage) bool {
	if len(m.Blocks) == 1 && len(m.Blocks[0]) > syncPageBytes {
		return len(m.Transactions) == 0
	}
	size := encodedSize(m.Blocks)
	return len(m.Blocks) <= maxPageBlocks && size <= syncPageBytes && encodedSize(m.Transactions)+size <= syncResponseBytes
}

func encodedSize(values [][]byte) int {
	n := 0
	for _, v := range values {
		n += len(v)
	}
	return n
}
