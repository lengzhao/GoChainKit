package composed

import (
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// outboxRoot commits the cross-shard messages a model emitted through
// receipts (protocol.md D9); models without an outbox commit nothing.
func (p *Protocol) outboxRoot(receipts []core.Receipt) ([]byte, error) {
	o, ok := p.engine.(shardcap.Outbox)
	if !ok {
		return nil, nil
	}
	msgs, e := o.OutboxMessages(receipts)
	if e != nil {
		return nil, fmt.Errorf("outbox: %w", e)
	}
	if len(msgs) == 0 {
		return nil, nil
	}
	platform := o.PlatformID()
	ids := make([][]byte, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID(platform)
	}
	return shardcap.MerkleRoot(ids), nil
}

// Outbox returns the messages and their IDs committed by block b given its
// receipts, after checking them against Header.Outbox.
func (p *Protocol) Outbox(b core.Block, receipts []core.Receipt) ([]shardcap.Message, [][]byte, error) {
	v, e := Unwrap(b)
	if e != nil {
		return nil, nil, e
	}
	o, ok := p.engine.(shardcap.Outbox)
	if !ok {
		return nil, nil, fmt.Errorf("model has no cross-shard outbox")
	}
	msgs, e := o.OutboxMessages(receipts)
	if e != nil {
		return nil, nil, e
	}
	ids := make([][]byte, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID(o.PlatformID())
	}
	if root := shardcap.MerkleRoot(ids); string(root) != string(v.Header.Outbox) {
		return nil, nil, fmt.Errorf("receipts do not match the block outbox")
	}
	return msgs, ids, nil
}
