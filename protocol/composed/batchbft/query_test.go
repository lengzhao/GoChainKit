package batchbft

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lengzhao/GoChainKit/api/height"
	client "github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/gateway"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/shard"
)

func TestInstalledFinalityQuery(t *testing.T) {
	n := newNetwork(t)
	id := n.extend(n.genesis, 23, false)
	must(t, n.batch.Refresh(n.ctx))
	n.decide(id)
	index, err := height.New(height.Config{}, height.Deps{Protocol: n.protocols[0], Ledger: n.ledger})
	must(t, err)
	srv, err := neighbor.NewServer(neighbor.ServerConfig{Shard: 1}, neighbor.ServerDeps{Ledger: n.ledger, Protocol: n.protocols[0], Heights: index})
	must(t, err)
	mux := http.NewServeMux()
	for _, r := range srv.Routes() {
		mux.Handle(r.Pattern, r.Handler)
	}
	node := httptest.NewServer(mux)
	defer node.Close()
	gw, err := gateway.NewGateway(&shard.Manifest{Shards: []shard.Shard{{ID: 1}}}, [][]string{{node.URL}}, node.Client())
	must(t, err)
	proxy := httptest.NewServer(gw.Handler())
	defer proxy.Close()
	c := client.Gateway{BaseURL: proxy.URL, HTTP: proxy.Client()}
	before, err := c.Finality(n.ctx, 1, 1)
	must(t, err)
	if before.Final || before.CheckpointHeight != 0 || before.Checkpoint != hex.EncodeToString([]byte(n.genesis)) {
		t.Fatal(before)
	}
	must(t, n.batch.Publish(n.ctx))
	after, err := c.Finality(n.ctx, 1, 1)
	must(t, err)
	if !after.Final || after.CheckpointHeight != 23 || after.Checkpoint != hex.EncodeToString([]byte(id)) || before.Block != after.Block {
		t.Fatal(after)
	}
	if _, err := c.Finality(n.ctx, 1, 24); err == nil {
		t.Fatal("future block")
	}
}
