package main

import (
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/command"
)

func TestCommands(t *testing.T) {
	r := commands()
	names := []string{"init", "keygen", "config", "probe", "bench", "gateway", "isolation", "modes", "signers", "registry", "create", "expand", "audit"}
	if len(r) != len(names) {
		t.Fatal(r.Usage())
	}
	for _, name := range names {
		if r[name] == nil {
			t.Fatal(name)
		}
	}
	if r.Run(context.Background(), []string{"unknown"}) == nil {
		t.Fatal("unknown command accepted")
	}
}
func TestCommandPlugin(t *testing.T) {
	r := command.Registry{}
	called := false
	r.Add("test", func(ctx context.Context, args []string) error {
		called = len(args) == 1 && args[0] == "arg"
		return ctx.Err()
	})
	if err := r.Run(context.Background(), []string{"test", "arg"}); err != nil || !called {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("duplicate command accepted")
		}
	}()
	r.Add("test", r["test"])
}
