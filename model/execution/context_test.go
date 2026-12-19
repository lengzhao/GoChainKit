package execution

import (
	"context"
	"testing"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	contract "github.com/lengzhao/GoChainKit/cap/contract"
	shard "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

type txID string

func (id txID) ID() core.ID { return core.ID(id) }
func TestInvocationContext(t *testing.T) {
	id := uint64(3)
	c := Context{Metadata: Metadata{Shard: &id, PublicKey: []byte("caller")}, Tx: txID("tx"), Contract: asset.Address{9}, Block: &shard.Block{Slot: 19}}
	if c.ShardID() != 3 || c.TxID() != "tx" || c.Slot() != 19 || c.Address() != (asset.Address{9}) || c.Caller() != c.Metadata.Sender() {
		t.Fatal("wrong context")
	}
	event := contract.Event{Kind: "ok", Data: []byte{1}}
	if err := c.Emit(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	event.Data[0] = 2
	if c.Events()[0].Data[0] != 1 {
		t.Fatal("event storage aliases caller memory")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c.Emit(ctx, event) == nil || len(c.Events()) != 1 {
		t.Fatal("cancelled emission was recorded")
	}
}
