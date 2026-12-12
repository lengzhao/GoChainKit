package network

import (
	"context"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type cancelAfterCheck struct {
	context.Context
	calls atomic.Int32
}

func (c *cancelAfterCheck) Err() error {
	if c.calls.Add(1) > 1 {
		return context.Canceled
	}
	return nil
}

func TestBanPersistsAndRejectsBothDirections(t *testing.T) {
	ctx := context.Background()
	p := testprotocol.New("ban")
	path := filepath.Join(t.TempDir(), "bans.json")
	makeNode := func(path string) *Transport {
		n, e := NewLibp2p(Config{BanFile: path}, Deps{Protocol: p, Identity: testIdentity()})
		if e != nil {
			t.Fatal(e)
		}
		if e = n.Handle(func(_ context.Context, _ string, payload []byte) ([]byte, error) { return payload, nil }); e != nil {
			t.Fatal(e)
		}
		if e = n.Start(ctx); e != nil {
			t.Fatal(e)
		}
		return n
	}
	a := makeNode("")
	defer a.Stop(ctx)
	b := makeNode(path)
	id := peerPart(a.Addresses()[0])
	if err := a.Connect(ctx, b.Addresses()[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Request(ctx, peerPart(b.Addresses()[0]), []byte("before")); err != nil {
		t.Fatal(err)
	}
	if err := b.Ban(&cancelAfterCheck{Context: ctx}, id); err != nil {
		t.Fatal(err)
	}
	if len(b.Peers()) != 0 {
		t.Fatal("ban did not disconnect")
	}
	if err := b.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	b = makeNode(path)
	defer b.Stop(ctx)
	if err := b.Connect(ctx, a.Addresses()[0]); err == nil {
		t.Fatal("outbound ban bypassed")
	}
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := a.Connect(c, b.Addresses()[0]); err == nil {
		if _, err := a.Request(c, peerPart(b.Addresses()[0]), []byte("test")); err == nil {
			t.Fatal("inbound ban bypassed")
		}
	}
	if len(b.Peers()) != 0 {
		t.Fatal("banned inbound peer connected")
	}
	if err := b.Unban(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := b.Connect(ctx, a.Addresses()[0]); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidBanFileFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bans.json")
	if err := os.WriteFile(path, []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLibp2p(Config{BanFile: path}, Deps{Protocol: testprotocol.New("invalid-ban"), Identity: testIdentity()}); err == nil {
		t.Fatal("invalid ban state accepted")
	}
}
