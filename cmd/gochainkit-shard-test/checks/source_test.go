package checks

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/nodeapi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/shard"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestSourceNetwork(t *testing.T) {
	path := os.Getenv("SOURCE_NETWORK")
	if path == "" {
		t.Skip("set SOURCE_NETWORK")
	}
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	d := isolation{c: nodeapi.Client{HTTP: &http.Client{Timeout: 5 * time.Second}}}
	b, e := os.ReadFile(path)
	check(e)
	check(json.Unmarshal(b, &d.layout))
	d.mf, e = shard.Load(d.layout.Manifest)
	check(e)
	ctx := t.Context()
	nodes := d.layout.Shards[0].Nodes
	api := nodes[0].API
	call, e := account.PublishCall([]byte("package contract\n//vm:view\nfunc Read() uint64{return 1}\n"), sha256.Sum256([]byte("gck/source/compiler/v1")), sha256.Sum256([]byte("gck/source/runtime/v1")), 10000)
	check(e)
	p, e := account.DecodePublish(call.Args)
	check(e)
	addr := fmt.Sprintf("%x", [32]byte(p.Address()))
	t.Log(addr)
	if os.Getenv("SOURCE_RESTART") == "" {
		f, e := d.funded(ctx, 1, api)
		check(e)
		defer clear(f.key)
		tx := account.Transaction{Shard: account.ShardID(1), Nonce: f.nonce + 1, MaxFee: assetcap.Units(10000000), Call: call}
		check(tx.Sign(ctx, gcked.Key(f.key), f.chain))
		raw, e := wirecodec.Marshal(tx)
		check(e)
		body, e := json.Marshal(map[string][]byte{"data": raw})
		check(e)
		status, out, e := d.post(ctx, api+"/v1/transactions", body)
		check(e)
		t.Log(status, out)
		if status >= 300 {
			t.FailNow()
		}
	}
	for _, n := range nodes {
		deadline := time.Now().Add(110 * time.Second)
		for {
			var v struct{ Contract struct{ Status string } }
			e = d.c.Get(ctx, n.API+"/v1/contracts/"+addr, &v)
			if v.Contract.Status == "Active" {
				status, out, err := d.post(ctx, n.API+"/v1/contracts/query", []byte(fmt.Sprintf(`{"address":"%s","method":"Read","params":[],"gasLimit":1000000}`, addr)))
				if err == nil && status == 200 && fmt.Sprint(out["value"]) == "1" {
					t.Log(n.API, v, out)
					break
				}
				e = fmt.Errorf("%v %d %v", err, status, out)
			}
			if time.Now().After(deadline) {
				t.Fatal(n.API, v, e)
			}
			time.Sleep(time.Second)
		}
	}
}
