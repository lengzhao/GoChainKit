package account_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
)

// TestGovernanceWithContractMessages: contract calls and a member change
// share one parent block and one child edge. The parent sends a Ping call
// and the deciding vote in the same block while child 4 is faulty; the
// child's empty blocks consume both (the change ignores a failing call's
// rollback next to it), replay identically, refuse a second delivery of the
// call and ignore a replayed change. Calls keep running before and after the
// new members take over, and a second change must continue the epochs.
func TestGovernanceWithContractMessages(t *testing.T) {
	gov := &system.GovernanceConfig{MinStake: assetcap.Units(100), FaultSlots: 4, ActivationDelay: 5}
	src, dst := newShardWith(t, 2, account.GasSchedule{}, gov), newShardWith(t, 4, account.GasSchedule{}, gov)
	pkg := compile(t, pingSource)
	address, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*shardChain{src, dst} {
		if _, rs := c.run(nil, c.deploy(pkg)); rs[0].Status != account.StatusSuccess {
			t.Fatalf("shard %d deploy %+v", c.id, rs[0])
		}
	}
	staked, err := src.try(nil, src.sign(account.Transaction{Kind: account.KindCall, Fee: assetcap.Units(1), Payload: system.Election.MustCall("Stake", system.StakeArgs{Amount: assetcap.Units(500)})}))
	if err != nil {
		t.Fatal(err)
	}
	src.commit(staked)

	set := memberSet("call-gov", 4)
	vote := func(epoch uint64, ms []valcap.Member) core.Transaction {
		return src.sign(account.Transaction{Kind: account.KindCall, Fee: assetcap.Units(1), Payload: system.Election.MustCall("Vote", system.VoteArgs{Child: account.ShardID(4), Vote: &system.Vote{Epoch: epoch, Members: ms}})})
	}
	// A healthy child cannot be voted on; the call alone goes through.
	if _, err := src.try(nil, vote(1, set)); err == nil {
		t.Fatal("vote accepted while the child produces")
	}
	src.nonce--
	src.slot--

	src.faults = map[uint64]uint64{4: gov.FaultSlots, 5: gov.FaultSlots}
	ping, decide := src.call(address, "Ping", uint64(4), int64(5)), vote(1, set)
	out, err := src.try(nil, ping, decide)
	if err != nil {
		t.Fatal(err)
	}
	src.commit(out)
	emit := src.slot
	msgs := sent(t, src.engine, out)
	if len(msgs) != 2 || !isVMAndMembers(msgs) {
		t.Fatalf("parent sent %+v", msgs)
	}
	if msgs[0].ID() == msgs[1].ID() {
		t.Fatal("call and member change share a message ID")
	}
	for _, m := range msgs {
		if m.Origin != 2 || m.Dst != 4 || m.NextHop != 4 || m.Validate() != nil {
			t.Fatalf("message %+v: %v", m, m.Validate())
		}
	}
	_, input, _ := system.Receiver(msgs[1])
	change, err := shardcap.DecodeMemberChange(input)
	if err != nil || change.Epoch != 1 || change.Activation != emit+gov.ActivationDelay {
		t.Fatalf("change %+v %v", change, err)
	}

	// Child, during its outage: one empty block K slots later consumes a
	// failing call, the member change and the Ping in that order.
	dst.slot = emit + 3 - 1
	bad := callEnvelope(2, 4, 70, 0, address, "Pong", int64(-1))
	inbound := []shardcap.Envelope{bad, msgs[1], msgs[0]}
	before := dst.state
	got, _ := dst.run(inbound)
	if r, ok := dst.result(bad); !ok || r.Status != account.CallFailed {
		t.Fatalf("failing call %+v %v", r, ok)
	}
	if r, ok := dst.result(msgs[0]); !ok || r.Status != account.CallSuccess {
		t.Fatalf("ping %+v %v", r, ok)
	}
	gv := governed(t, dst)
	if gv.PendingEpoch != 1 || gv.PendingHeight != change.Activation || shardcap.SetID(gv.Pending) != shardcap.SetID(set) {
		t.Fatalf("pending %+v", gv)
	}
	if n := dst.pongs(address); n != 5 {
		t.Fatalf("pongs %d", n)
	}
	again, err := dst.engine.ExecuteInContext(context.Background(), core.NewMapState(before, ""), nil, dst.env(inbound...).at(dst.slot))
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("replay diverged: %v", err)
	}
	// Second delivery: both messages are refused before any write.
	if _, err := dst.try(msgs[:1]); err == nil || !strings.Contains(err.Error(), "already consumed") {
		t.Fatalf("second call delivery: %v", err)
	}
	dst.slot--
	if out, err := dst.try(msgs[1:]); err == nil || !strings.Contains(err.Error(), "already consumed") || len(out.Writes) != 0 {
		t.Fatalf("replayed change wrote %v (%v)", out.Writes, err)
	}
	dst.slot--

	// Up to and past the activation height calls keep flowing.
	for dst.slot+1 < change.Activation {
		dst.run([]shardcap.Envelope{callEnvelope(2, 4, byte(80+dst.slot), 0, address, "Pong", int64(1))})
	}
	if gv := governed(t, dst); gv.Epoch != 0 {
		t.Fatalf("switched early %+v at %d", gv, dst.slot)
	}
	dst.run([]shardcap.Envelope{callEnvelope(2, 4, 99, 0, address, "Pong", int64(1))})
	if gv := governed(t, dst); gv.Epoch != 1 || gv.Pending != nil || shardcap.SetID(gv.Members) != shardcap.SetID(set) {
		t.Fatalf("at activation %d: %+v", dst.slot, gv)
	}
	want := int64(5 + change.Activation - (emit + 3))
	if n := dst.pongs(address); n != want {
		t.Fatalf("pongs %d, want %d", n, want)
	}
	// An out-of-order epoch is ignored; the next one is accepted.
	skip := shardcap.MemberChange{Epoch: 3, Activation: dst.slot + 10, Members: memberSet("skip", 4)}
	next := shardcap.MemberChange{Epoch: 2, Activation: dst.slot + 10, Members: memberSet("next", 4)}
	dst.run([]shardcap.Envelope{membersEnvelope(2, 4, 90, skip), membersEnvelope(2, 4, 91, next)})
	if gv := governed(t, dst); gv.PendingEpoch != 2 || shardcap.SetID(gv.Pending) != shardcap.SetID(next.Members) {
		t.Fatalf("epoch order %+v", gv)
	}
}

func governed(t *testing.T, c *shardChain) shardcap.Governed {
	t.Helper()
	g, err := system.ReadGoverned(context.Background(), core.NewMapState(c.state, ""))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func memberSet(tag string, n int) []valcap.Member {
	var out []valcap.Member
	for i := range n {
		seed := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", tag, i)))
		k := ed25519.NewKeyFromSeed(seed[:])
		out = append(out, valcap.Member{ID: core.ID(fmt.Sprintf("%s-%d", tag, i)), Key: signcap.PublicKey{Algorithm: "ed25519", Bytes: k[32:]}})
	}
	return out
}

func membersEnvelope(origin, dst uint64, tag byte, c shardcap.MemberChange) shardcap.Envelope {
	return shardcap.Envelope{Version: shardcap.EnvelopeVersion, Platform: xPlatform, Origin: origin, OriginTx: [32]byte{tag},
		Dst: dst, NextHop: dst, Payload: system.Election.Message(system.ApplyMembers, c.Encode()).Encode()}
}

func isVMAndMembers(ms []shardcap.Envelope) bool {
	c, err := shardcap.DecodeCall(ms[0].Payload)
	name, _, e := system.Receiver(ms[1])
	return err == nil && c.Gas > 0 && e == nil && name == system.ApplyMembers
}
