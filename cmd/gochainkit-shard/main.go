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
)

const usage = "usage: gochainkit-shard init|keygen|config|probe|bench|gateway|isolation|modes|signers|registry|create|expand|audit [flags]"

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var e error
	switch os.Args[1] {
	case "init":
		e = runInit(ctx, os.Args[2:])
	case "keygen":
		e = runKeygen(ctx, os.Args[2:])
	case "config":
		e = runConfig(ctx, os.Args[2:])
	case "probe":
		e = runProbe(ctx, os.Args[2:])
	case "bench":
		e = runBench(ctx, os.Args[2:])
	case "gateway":
		e = runGateway(ctx, os.Args[2:])
	case "isolation":
		e = runIsolation(ctx, os.Args[2:])
	case "modes":
		e = runModes(ctx, os.Args[2:])
	case "signers":
		e = runSigners(ctx, os.Args[2:])
	case "create":
		e = runCreate(ctx, os.Args[2:])
	case "expand":
		e = runExpand(ctx, os.Args[2:])
	case "registry":
		e = runRegistry(ctx, os.Args[2:])
	case "audit":
		e = runAudit(ctx, os.Args[2:])
	default:
		e = fmt.Errorf(usage)
	}
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
