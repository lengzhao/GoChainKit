// gochainkit-shard generates and observes sharded PoA networks described by a
// platform manifest (docs/sharding/protocol.md, docs/sharding/network.md).
//
//	init    one-host network: N shards × n members, keys, manifest, node configs
//	keygen  one member's encrypted keystore (consensus + p2p), prints its public identity
//	config  node configuration for one manifest member and its existing keystore
//	probe   watch running nodes: slots, missed blocks, drift, rotation, state roots
//	gateway route transactions and account queries to their shard; per-shard reads
//	isolation multi-shard acceptance checks against a running network and gateway
//	modes   full/local verification checks: state roots, signers, trusted checks, catch-up
//	signers offline audit of a stopped full node: authorized producer, proof present, proof verified
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/audit"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/checks"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/command"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/gateway"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/loadtest"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/platform"
)

func commands() command.Registry {
	r := command.Registry{}
	platform.Register(r)
	gateway.Register(r)
	checks.Register(r)
	loadtest.Register(r)
	audit.Register(r)
	return r
}

func main() {
	r := commands()
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, r.Usage())
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := r.Run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
