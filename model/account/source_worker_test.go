package account_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/contract"
	q "github.com/lengzhao/GoChainKit/contract/buildqueue"
	"github.com/lengzhao/GoChainKit/contract/compiler"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	sq "github.com/lengzhao/GoChainKit/shard/account/sourcequeue"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	walletks "github.com/lengzhao/GoChainKit/wallet/account/keystore"
	"os"
	"testing"
	"time"
)

func TestSourceWorker(t *testing.T) {
	image := os.Getenv("GCK_WORKER")
	if image == "" {
		t.Skip("set GCK_WORKER to local image ID")
	}
	for i, src := range []string{`package contract
import a "github.com/lengzhao/GoChainKit/contract/asset"
//vm:view
func Read() uint64 { return 1 }
func Pay() (string,error){return a.Collect("1")}`, "package contract\nfunc Bad(", "package contract\nfunc Bad() uint64{return missing}", "package contract\nvar x int\nfunc Bad() int{return x}"} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			cfg := sourceRules()
			cfg.ABIBytes = 8192
			cfg.DueABIBytes = 16384
			profile := q.Profile{Compiler: fmt.Sprintf("%x", cfg.Compiler), Runtime: fmt.Sprintf("%x", cfg.Runtime)}
			queue, e := q.New(q.Config{Workers: 1, MaxRecords: 2, MaxSourceBytes: 256, Timeout: 90 * time.Second, Retry: time.Second}, q.Deps{Builder: q.Docker{profile: image}})
			if e != nil {
				t.Fatal(e)
			}
			res := sq.Resolver{Queue: queue}
			c := newSourceShard(t, 2, account.GasSchedule{}, cfg, res)
			tx := publication(t, src, 10000)
			p, _ := account.DecodePublish(tx.Args)
			key := account.SourceKey(p.Address())
			c.run(nil, c.sign(tx))
			rec, e := account.DecodeSource(c.state[key])
			if e != nil {
				t.Fatal(e)
			}
			chain := c.engine.Chain()
			job := sq.Record(chain, 2, rec)
			c.slot = 41
			// No worker yet. A deadline must abort settlement, never reject source.
			limited, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer stop()
			if _, e = c.engine.ExecuteInContext(limited, core.NewMapState(c.state, ""), nil, c.env()); !errors.Is(e, q.ErrUnavailable) || !errors.Is(e, context.DeadlineExceeded) {
				t.Fatalf("unavailable settlement: %v", e)
			}
			c.slot--
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); queue.Run(ctx) }()
			defer func() { cancel(); <-done }()
			wait := func() {
				deadline := time.Now().Add(95 * time.Second)
				for {
					_, err := res.Resolve(ctx, chain, 2, rec)
					if err == nil {
						return
					}
					if time.Now().After(deadline) {
						t.Fatal(err)
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
			wait()
			if i == 0 {
				for _, window := range []uint64{30, 4} {
					if window != 30 {
						cfg.Window = &window
					}
					var first [2]string
					for replay := 0; replay < 2; replay++ {
						relay := account.GoContract{ID: system.SystemContract(8), Version: "1", Methods: map[string]account.GoMethod{
							"Relay": account.TypedMethod(5, func(g *account.GoContext, _ uint64) (uint64, error) {
								return account.CallAs[uint64](g, p.Address(), "Read")
							}),
						}}
						node := newSourceShard(t, 2, account.GasSchedule{}, cfg, res, relay)
						nested := func() core.Transaction { return node.call(account.ContractID(relay.ID.Address()), "Relay", uint64(1)) }
						if window == 30 {
							node.run(nil, node.sign(tx))
						} else {
							node.run(nil, walletPublication(t, node, p.Source, *cfg))
						}
						addr := account.ContractID(p.Address())
						query := func(method string, want string) {
							in, _ := contract.EncodeCall(method)
							got, err := node.engine.QueryCall(ctx, core.NewMapState(node.state, ""), node.env(), account.EncodedCall(p.Address(), in, 1000000))
							if err != nil || string(got.Status) != want {
								t.Fatalf("%s got %+v %v", method, got, err)
							}
						}
						query("Read", string(account.StatusRevert))
						early := callEnvelope(4, 2, 57, 0, addr, "Read")
						_, pending := node.run([]shardcap.Envelope{early}, node.call(addr, "Read"), nested())
						if got, ok := node.result(early); !ok || got.Status != account.CallFailed {
							t.Fatalf("pending inbound %+v", got)
						}
						if pending[0].Status != account.StatusRevert || pending[1].Status != account.StatusRevert {
							t.Fatal(pending)
						}

						for node.slot < 10+window {
							node.run(nil)
						}
						msg := callEnvelope(4, 2, 58, 0, addr, "Read")
						out, rs := node.run([]shardcap.Envelope{msg}, node.call(addr, "Read"), nested())
						if got, ok := node.result(msg); !ok || got.Status != account.CallSuccess {
							t.Fatalf("activation inbound %+v", got)
						}
						if output[uint64](t, rs[0]) != 1 || output[uint64](t, rs[1]) != 1 {
							t.Fatal(rs)
						}
						query("Read", string(account.StatusSuccess))
						query("Pay", string(account.StatusRevert))
						verifyGateway(t, node, p)
						root, err := new(composed.Protocol).CommitState(ctx, core.NewMapState(node.state, ""), nil, nil)
						if err != nil {
							t.Fatal(err)
						}
						data := []byte("gochainkit/composed/receipts/v1\x00")
						for _, r := range out.Receipts {
							data = binary.BigEndian.AppendUint64(data, uint64(len(r.TransactionID)))
							data = append(data, r.TransactionID...)
							data = binary.BigEndian.AppendUint64(data, uint64(len(r.Data)))
							data = append(data, r.Data...)
						}
						roots := [2]string{string(root), string(composed.DoubleHash(data))}
						t.Logf("window=%d replay=%d state=%x receipts=%x", window, replay, roots[0], roots[1])
						if replay == 1 && roots != first {
							t.Fatal("replay mismatch")
						}
						first = roots
					}
				}
			}
			c.run(nil)
			rec, e = account.DecodeSource(c.state[key])
			if e != nil {
				t.Fatal(e)
			}
			if i != 0 {
				_, failed := c.run(nil, c.call(account.ContractID(p.Address()), "Bad"))
				if failed[0].Status != account.StatusRevert {
					t.Fatal(failed)
				}
				if rec.Result.Status != account.Rejected || rec.Result.Code != uint64(i) {
					t.Fatal(rec.Result)
				}
				return
			}
			if rec.Result.Status != account.Active {
				t.Fatal(rec.Result)
			}
			active, e := compiler.ReadActive(c.state[key])
			if e != nil {
				t.Fatal(e)
			}
			preview, e := compiler.PreviewSource([]byte(src))
			if e != nil || preview.LinkedSHA256 == preview.SourceSHA256 || preview.LinkedSHA256 != active.LinkedSHA256 || preview.ABISHA256 != active.ABISHA256 {
				t.Fatal("linked ABI mismatch", e)
			}
			job = sq.Record(chain, 2, rec)
			if e = queue.Reconcile([]q.Record{job}); e != nil {
				t.Fatal(e)
			}
			queue.Clear()
			_, cold := c.run(nil, c.call(account.ContractID(p.Address()), "Read"))
			if output[uint64](t, cold[0]) != 1 {
				t.Fatal(cold)
			}
			_, retry := c.run(nil, c.call(account.ContractID(p.Address()), "Read"))
			if output[uint64](t, retry[0]) != 1 {
				t.Fatal(retry)
			}
			if _, e = queue.Lookup(job); e != nil {
				t.Fatal(e)
			}
		})
	}
}

// Exercise the same publication through the wallet and the node wire decoder.
func walletPublication(t *testing.T, node *shardChain, source []byte, cfg account.SourceConfig) core.Transaction {
	t.Helper()
	ctx := t.Context()
	platform := &wallet.Platform{Platform: fmt.Sprintf("%x", xPlatform), Shards: []wallet.Shard{
		{ID: node.id, Network: "fixture", Chain: fmt.Sprintf("%x", []byte(node.engine.Chain()))},
	}}
	signer := walletks.Signer{S: suite.Key(node.key)}
	owner, err := signer.Owner(ctx, platform)
	if err != nil {
		t.Fatal(err)
	}
	node.nonce++
	intent, err := platform.BuildPublish(node.id, node.nonce, source, cfg)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := walletks.SignContract(ctx, wallet.Adapter{P: platform}, owner, &intent, nil, signer, func(context.Context, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString(signed.Data)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := node.engine.DecodeTransaction(data)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", []byte(admitted.ID())) != signed.ID {
		t.Fatal("wallet and node transaction IDs differ")
	}
	return admitted
}
