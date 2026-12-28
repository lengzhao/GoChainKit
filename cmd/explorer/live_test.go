package main

import (
	"context"
	"os"
	"testing"
)

func TestGatewayReadOnly(t *testing.T) {
	id := os.Getenv("GCK_TEST_TX")
	if id == "" {
		t.Skip("set GCK_TEST_TX to a local successful transfer")
	}
	old := gateway
	defer func() { gateway = old }()
	gateway = "http://127.0.0.1:31900/v1/shards/1/"
	p, err := detail(context.Background(), id)
	if err != nil || p.Tx.Status != "success" || p.Tx.Fee == "未知" || p.Tx.To == "" {
		t.Fatalf("%+v %v", p.Tx, err)
	}
	t.Logf("%+v", p.Tx)
}
