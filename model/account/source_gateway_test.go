package account_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lengzhao/GoChainKit/api"
	routes "github.com/lengzhao/GoChainKit/api/http/account"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/gateway"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/shard"
	walletgw "github.com/lengzhao/GoChainKit/wallet/account/gateway"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Single immutable block fixture over the signed block execution state.
type publishedSnapshot struct {
	*account.Engine
	node   *shardChain
	ledger *core.LedgerIdentity
	anchor core.ID
}

func (p publishedSnapshot) LedgerID() *core.LedgerIdentity { return p.ledger }
func (p publishedSnapshot) Snapshot(_ context.Context, id core.ID) (core.ID, core.StateReader, error) {
	if id != "" && id != p.anchor {
		return "", nil, core.ErrNotFound
	}
	return p.anchor, core.NewMapState(p.node.state, ""), nil
}
func (p publishedSnapshot) Block(context.Context, core.ID) (api.BlockView, error) {
	return api.BlockView{}, core.ErrNotFound
}
func (p publishedSnapshot) DecodeBlock([]byte) (core.Block, error) { return nil, core.ErrNotFound }
func (p publishedSnapshot) QueryContext(_ context.Context, _ model.BlockHistory, id core.ID) (model.ExecutionContext, error) {
	if id != p.anchor {
		return nil, core.ErrNotFound
	}
	return p.node.env(), nil
}
func verifyGateway(t *testing.T, node *shardChain, p account.Publication) {
	t.Helper()
	anchor := core.ID(strings.Repeat("b", 32))
	at := fmt.Sprintf("%x", []byte(anchor))
	serve := func(node *shardChain) *httptest.Server {
		fixture := publishedSnapshot{node.engine, node, core.NewLedgerIdentity(), anchor}
		r, err := routes.New(routes.Config{}, routes.Deps{Reader: node.engine, Protocol: fixture, Query: fixture})
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		for _, route := range r.Routes() {
			mux.Handle(route.Pattern, route.Handler)
		}
		return httptest.NewServer(mux)
	}
	srv := serve(node)
	defer srv.Close()
	pending := newSourceShard(t, 1, account.GasSchedule{}, sourceRules(), &outcome{})
	pending.run(nil, pending.sign(publication(t, string(p.Source), 10000)))
	other := serve(pending)
	defer other.Close()
	g, err := gateway.NewGateway(&shard.Manifest{Shards: []shard.Shard{{ID: 1}, {ID: 2}}}, [][]string{{other.URL}, {srv.URL}}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(g.Handler())
	defer gw.Close()
	client := walletgw.Gateway{Base: gw.URL, HTTP: gw.Client()}
	snapshot, err := client.Contract(t.Context(), 2, p.Address(), "")
	if err != nil {
		t.Fatal(err)
	}
	value, receipt, err := client.Query(t.Context(), snapshot, 1000000, "Read")
	if err != nil || value != "1" {
		t.Fatal(value, receipt, err)
	}
	if _, err = client.Contract(t.Context(), 2, p.Address(), strings.Repeat("ff", 32)); err == nil {
		t.Fatal("unknown anchor")
	}
	pendingSnapshot, err := client.Contract(t.Context(), 1, p.Address(), "")
	if err != nil || pendingSnapshot.Meta.Status != "Pending" {
		t.Fatal(pendingSnapshot, err)
	}
	if _, _, err = client.Query(t.Context(), pendingSnapshot, 1000000, "Read"); err == nil {
		t.Fatal("pending view")
	}
	addr := fmt.Sprintf("%x", [32]byte(p.Address()))
	request := func(id, path, body string, status int) map[string]any {
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req, _ := http.NewRequest(method, gw.URL+"/v1/shards/"+id+"/contracts/"+path, strings.NewReader(body))
		res, e := gw.Client().Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != status {
			t.Fatalf("%s %d %s", path, res.StatusCode, b)
		}
		var out map[string]any
		if status == 200 && (json.Unmarshal(b, &out) != nil || out["at"] != at) {
			t.Fatal(string(b))
		}
		return out
	}
	for _, suffix := range []string{"", "/source", "/abi"} {
		v := request("2", addr+suffix+"?at="+at, "", 200)
		if v["contract"].(map[string]any)["status"] != "Active" {
			t.Fatal(v)
		}
		request("2", addr+suffix+"?at=ff", "", 404)
	}
	body := fmt.Sprintf(`{"address":"%s","method":"Read","params":[],"gasLimit":1000000}`, addr)
	out := request("2", "query?at="+at, body, 200)
	if out["value"] != "1" {
		t.Fatal(out)
	}
	t.Log("Active View", out)
	request("2", "query?at=ff", body, 404)
	request("3", "query", body, 404)
	request("1", addr+"/abi", "", 409)
	if v := request("1", addr, "", 200); v["contract"].(map[string]any)["status"] != "Pending" {
		t.Fatal(v)
	}
	if v := request("1", "query", body, 200); v["result"].(map[string]any)["status"] != "inactive" {
		t.Fatal(v)
	}
	if v := request("2", "query", strings.Replace(body, "Read", "Pay", 1), 200); v["result"].(map[string]any)["status"] != "not_view" {
		t.Fatal(v)
	}
	other.Close()
	request("1", "query", body, 502)
}
