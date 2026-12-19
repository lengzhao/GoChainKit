package system

import (
	"bytes"
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/model/execution"
)

// Every entry must bind its address to its exact argument type. This test
// deliberately stops before value validation (zero amounts, empty proofs).
func TestMethodBoundaries(t *testing.T) {
	for name, spec := range methods {
		t.Run(name, func(t *testing.T) {
			p, err := spec.contract.Call(name, spec.args())
			if err != nil {
				t.Fatal(err)
			}
			v, err := Decode(execution.Metadata{}, p)
			if err != nil || v.Method != name {
				t.Fatalf("decode %s: %v", name, err)
			}
			other, err := v.Encode()
			if err != nil || other.Contract != p.Contract || !bytes.Equal(other.Input, p.Input) {
				t.Fatalf("unstable argument encoding: %v", err)
			}
			for c := ShardManager; c <= CrossShard; c++ {
				if c == spec.contract {
					continue
				}
				bad := p
				bad.Contract = c.Address()
				if _, err := Decode(execution.Metadata{}, bad); err == nil {
					t.Fatalf("accepted %s at address %d", name, c)
				}
			}
			var in NativeInput
			if err := wirecodec.Unmarshal(p.Input, &in); err != nil {
				t.Fatal(err)
			}
			in.Args, err = wirecodec.Marshal(struct{ Op uint64 }{7})
			if err != nil {
				t.Fatal(err)
			}
			p.Input, err = wirecodec.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Decode(execution.Metadata{}, p); err == nil {
				t.Fatal("accepted an extra operation field")
			}
		})
	}
}

func TestSystemQueriesWithoutAccountEngine(t *testing.T) {
	e := New(&ShardConfig{ID: 1, Management: &Management{Initial: map[uint64]uint64{1: 0}, CreateFee: asset.Units(19)}}, nil)
	v, err := e.ReadSystem(context.Background(), nil, ShardManager.Address(), "GetCreateFee", 0)
	if err != nil || v != asset.Units(19) {
		t.Fatalf("fee %v: %v", v, err)
	}
}

func TestNativeReceiverBoundaries(t *testing.T) {
	for _, method := range []string{Receive, ReceiveStake, ReceiveCandidate} {
		for contract := ShardManager; contract <= CrossShard; contract++ {
			if _, err := contract.Call(method, struct{}{}); err == nil {
				t.Fatalf("public %s", method)
			}
		}
	}
	call := CrossShard.Message(Receive, shard.Transfer{Amount: asset.Units(1)}.Encode())
	m := shard.Envelope{Origin: 1, Dst: 2, Payload: call.Encode()}
	if name, _, err := Receiver(m); err != nil || name != Receive {
		t.Fatalf("receiver %s %v", name, err)
	}
	for _, change := range []func(*shard.Call){
		func(c *shard.Call) { c.From = Election.Address() },
		func(c *shard.Call) { c.From = [32]byte{1} },
		func(c *shard.Call) { c.Contract = Election.Address() },
		func(c *shard.Call) { c.Gas = 1 },
	} {
		bad := call
		change(&bad)
		m.Payload = bad.Encode()
		if _, _, err := Receiver(m); err == nil {
			t.Fatal("forged receiver accepted")
		}
	}
}

func TestElectionHasNoParentOverride(t *testing.T) {
	for _, method := range []string{"Stake", "Unstake", "Vote"} {
		if _, err := Election.Call(method, struct{}{}); err == nil {
			t.Fatalf("accepted %s", method)
		}
	}
	m := shard.Envelope{Origin: 1, Dst: 2, Payload: Election.Message("ApplyMembers", nil).Encode()}
	if _, _, err := Receiver(m); err == nil {
		t.Fatal("accepted a parent roster override")
	}
}
