package poa

import (
	"bytes"
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/contract/compiler"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/storage/journal"
)

// Send from 1 to 2, then explicitly return to 1 in a block without user transactions.
func TestInboundSendRestart(t *testing.T) {
	ctx := t.Context()
	pkg, err := compiler.Compile(ctx, `package contract
import "github.com/lengzhao/GoChainKit/contract/crosschain"
func Start()(string,error){return crosschain.Send(2,"",700000,"Relay")}
func Relay()(string,error){return crosschain.Send(1,"",200000,"Finish")}
func Finish()uint64{return crosschain.SourceShard()}
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const perByte = 5000
	runtime, err := contract.Open(ctx, contract.Config{CacheDir: t.TempDir(), Timeout: "5m", CrossByteGas: perByte})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runtime.Stop(context.Background()) })
	j, err := journal.New(journal.Config{})
	if err != nil {
		t.Fatal(err)
	}
	net := newNeighborNetWith(t, neighborSpec{k: nbrK, balances: [2]uint64{100_000_000, 100_000_000}, contracts: &account.ContractConfig{Runtime: runtime, Journals: j}})
	code, err := account.CompressCode(pkg)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		net.submit(i, account.Transaction{Shard: account.ShardID(uint64(i + 1)), Nonce: 1, MaxFee: asset.Units(11_000_000), Call: account.DeployCall(code, 11_000_000)})
	}
	net.step()
	addr, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	to, err := account.ContractAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	input, err := contract.EncodeCall("Start")
	if err != nil {
		t.Fatal(err)
	}
	net.submit(0, account.Transaction{Shard: account.ShardID(1), Nonce: 2, MaxFee: asset.Units(2_000_000), Call: account.EncodedCall(to, input, 2_000_000)})
	for range nbrK + 1 {
		net.step()
	}
	relay := net.shards[1]
	node := relay.nodes[0]
	at := net.atHeight(1, 2+nbrK)
	_, rs, err := node.store.ReceiptBlock(ctx, at)
	if err != nil || len(rs) != 1 || !node.p.IsBlockReceipt(rs[0]) {
		t.Fatalf("relay receipts: %v %v", rs, err)
	}
	record, err := account.DecodeReceipt(rs[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	finish, err := contract.EncodeCall("Finish")
	if err != nil {
		t.Fatal(err)
	}
	if minGas := uint64(200000 + contract.CrossChainSendGas + len(finish)*perByte); record.GasUsed < minGas || record.GasUsed > 700000 {
		t.Fatalf("relay used %d gas, want %d..700000", record.GasUsed, minGas)
	}
	if len(relay.block(node, at).Transactions) != 0 {
		t.Fatal("unexpected local transaction")
	}
	hot, err := (clusterServing{relay}).Outbox(ctx, at, 1)
	if err != nil || len(hot) != 1 {
		t.Fatalf("hot outbox: %v %v", hot, err)
	}
	relay.crash(node)
	relay.start(node)
	cold, err := (clusterServing{relay}).Outbox(ctx, at, 1)
	if err != nil || len(cold) != 1 || !bytes.Equal(hot[0], cold[0]) {
		t.Fatalf("cold outbox: %v %v", cold, err)
	}
	for range nbrK {
		net.step()
	}
	ms, err := account.ReceiptMessages(rs[0].Data, net.layouts[1].Platform)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := net.shards[0].nodes[0].store.Snapshot(ctx, net.atHeight(0, 2+2*nbrK))
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	r, ok, err := account.ReadMessageResult(ctx, snap, ms[0].ID())
	if err != nil || !ok || r.Status != account.CallSuccess {
		t.Fatalf("final result %+v %v %v", r, ok, err)
	}
}
