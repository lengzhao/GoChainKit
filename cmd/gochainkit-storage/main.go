// gochainkit-storage runs ledger maintenance and local online snapshot export.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	_ "github.com/lengzhao/GoChainKit/api"
	_ "github.com/lengzhao/GoChainKit/api/height"
	_ "github.com/lengzhao/GoChainKit/api/http"
	_ "github.com/lengzhao/GoChainKit/api/http/account"
	_ "github.com/lengzhao/GoChainKit/api/http/bitcoin"
	_ "github.com/lengzhao/GoChainKit/api/http/evm"
	_ "github.com/lengzhao/GoChainKit/api/http/height"
	_ "github.com/lengzhao/GoChainKit/api/http/ops"
	_ "github.com/lengzhao/GoChainKit/api/http/utxo"
	_ "github.com/lengzhao/GoChainKit/api/metrics"
	_ "github.com/lengzhao/GoChainKit/builder"
	_ "github.com/lengzhao/GoChainKit/builder/selector"
	"github.com/lengzhao/GoChainKit/cap/chain"
	_ "github.com/lengzhao/GoChainKit/consensus"
	_ "github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	_ "github.com/lengzhao/GoChainKit/keystore"
	_ "github.com/lengzhao/GoChainKit/keystore/ed25519"
	_ "github.com/lengzhao/GoChainKit/keystore/secret"
	_ "github.com/lengzhao/GoChainKit/keystore/signer"
	_ "github.com/lengzhao/GoChainKit/mempool"
	_ "github.com/lengzhao/GoChainKit/mempool/compact"
	_ "github.com/lengzhao/GoChainKit/model/account"
	_ "github.com/lengzhao/GoChainKit/model/bitcoin"
	_ "github.com/lengzhao/GoChainKit/model/evm"
	_ "github.com/lengzhao/GoChainKit/model/utxo"
	_ "github.com/lengzhao/GoChainKit/network"
	_ "github.com/lengzhao/GoChainKit/network/identity"
	_ "github.com/lengzhao/GoChainKit/network/router"
	_ "github.com/lengzhao/GoChainKit/node"
	_ "github.com/lengzhao/GoChainKit/node/application"
	"github.com/lengzhao/GoChainKit/node/assembly"
	_ "github.com/lengzhao/GoChainKit/node/capabilities"
	_ "github.com/lengzhao/GoChainKit/protocol/composed"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/poa"
	_ "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	_ "github.com/lengzhao/GoChainKit/protocol/kv"
	_ "github.com/lengzhao/GoChainKit/protocol/powkv"
	_ "github.com/lengzhao/GoChainKit/replication"
	_ "github.com/lengzhao/GoChainKit/replication/body"
	_ "github.com/lengzhao/GoChainKit/replication/materializer"
	_ "github.com/lengzhao/GoChainKit/replication/neighbor"
	_ "github.com/lengzhao/GoChainKit/storage"
	_ "github.com/lengzhao/GoChainKit/storage/admin"
	_ "github.com/lengzhao/GoChainKit/storage/archive"
	_ "github.com/lengzhao/GoChainKit/storage/backend"
	_ "github.com/lengzhao/GoChainKit/storage/journal"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
)

const usage = `Usage:
  gochainkit-storage backup --socket /private/path/admin.sock --out FILE
      Export a running node snapshot (alias: export); never overwrite FILE.
  gochainkit-storage import --config NODE.yaml --in FILE --db NEW_PATH [--ledger ledger]
      Restore and fully audit a snapshot (alias: restore) into a new database.
  gochainkit-storage verify --config NODE.yaml [--ledger ledger]
      Open the ledger described by the node configuration and re-derive every
      stored block (state tree, commitment, records). It does not modify an
      existing ledger; point it at the real data path.
  gochainkit-storage prune --config NODE.yaml --retain N [--ledger ledger]
      Stop the node first, then prune states outside the finality and retention boundaries.`

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		var u usageError
		if errors.As(err, &u) {
			fmt.Fprintln(os.Stderr, usage)
			os.Exit(2)
		}
		os.Exit(1)
	}
}

type usageError struct{ error }

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return usageError{errors.New("missing command")}
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	switch args[0] {
	case "backup", "export":
		socket := flags.String("socket", "", "private node admin socket")
		path := flags.String("out", "", "new snapshot path")
		if err := flags.Parse(args[1:]); err != nil || *socket == "" || *path == "" || flags.NArg() != 0 {
			return usageError{errors.New("backup requires --socket and --out")}
		}
		return backup(ctx, *socket, *path, out)
	case "import", "restore":
		config := flags.String("config", "", "node configuration")
		ledger := flags.String("ledger", "ledger", "ledger plugin id")
		input := flags.String("in", "", "snapshot file")
		dest := flags.String("db", "", "new database path")
		if err := flags.Parse(args[1:]); err != nil || *config == "" || *input == "" || *dest == "" || flags.NArg() != 0 {
			return usageError{errors.New("import requires --config, --in and --db")}
		}
		return restore(ctx, *config, *ledger, *input, *dest, out)

	case "verify":
		config := flags.String("config", "", "node configuration")
		ledger := flags.String("ledger", "ledger", "ledger plugin id in the configuration")
		if err := flags.Parse(args[1:]); err != nil || *config == "" || flags.NArg() != 0 {
			return usageError{errors.New("verify requires --config")}
		}
		return verify(ctx, *config, *ledger, out)
	case "prune":
		config := flags.String("config", "", "node configuration")
		ledger := flags.String("ledger", "ledger", "ledger plugin id")
		retain := flags.Uint64("retain", 0, "number of recent canonical edges to retain")
		if err := flags.Parse(args[1:]); err != nil || *config == "" || flags.NArg() != 0 {
			return usageError{errors.New("prune requires --config and --retain")}
		}
		hasRetain := false
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "retain" {
				hasRetain = true
			}
		})
		if !hasRetain {
			return usageError{errors.New("prune requires --retain")}
		}
		return prune(ctx, *config, *ledger, *retain, out)
	case "-h", "--help", "help":
		_, err := fmt.Fprintln(out, usage)
		return err
	}
	return usageError{fmt.Errorf("unknown command %q", args[0])}
}

type auditable interface {
	Start(context.Context) error
	Stop(context.Context) error
	VerifyAll(context.Context) error
	Head(context.Context) (core.ID, error)
}

// heightReader is implemented by branch ledgers (chain.AncestorIndex).
type heightReader interface {
	LedgerHeight(context.Context, core.ID) (uint64, error)
}

// verify builds only the ledger subgraph (protocol, backend, optional policy)
// so no network, keys or API are touched.
func verify(ctx context.Context, path, ledgerID string, out io.Writer) error {
	ledger, result, err := assembly.LoadFile[auditable](ctx, path, ledgerID)
	if err != nil {
		return fmt.Errorf("building ledger %q: %w", ledgerID, err)
	}
	// The head is reported so operators can compare ledgers before switching
	// (for example a restored snapshot against the original).
	var head string
	if err := runMaintenance(ctx, result, func() error {
		if err := ledger.VerifyAll(ctx); err != nil {
			return err
		}
		id, err := ledger.Head(ctx)
		if err != nil {
			return err
		}
		head = "head " + hex.EncodeToString([]byte(id))
		if h, ok := ledger.(heightReader); ok {
			if height, err := h.LedgerHeight(ctx, id); err == nil {
				head += fmt.Sprintf(" height %d", height)
			} else if !errors.Is(err, chain.ErrNoHeightIndex) {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("verification failed: %w", err)
	}
	_, err = fmt.Fprintf(out, "ledger verified: every stored block re-derived and its state tree checked\n%s\n", head)
	return err
}

// prune assembles only the offline ledger and its dependencies.
func prune(ctx context.Context, path, ledgerID string, retain uint64, out io.Writer) error {
	ledger, result, err := assembly.LoadFile[interface {
		Start(context.Context) error
		Stop(context.Context) error
		Prune(context.Context, uint64) error
	}](ctx, path, ledgerID)
	if err != nil {
		return fmt.Errorf("building ledger %q: %w", ledgerID, err)
	}
	if err = runMaintenance(ctx, result, func() error { return ledger.Prune(ctx, retain) }); err != nil {
		return fmt.Errorf("pruning failed: %w", err)
	}
	_, err = fmt.Fprintln(out, "state pruning completed")
	return err
}

// Build returns dependencies before their dependants; start them in that order.
func runMaintenance(ctx context.Context, result *build.Result, work func() error) (out error) {
	cleanup := context.WithoutCancel(ctx)
	for _, instance := range result.Instances {
		if err := ctx.Err(); err != nil {
			return err
		}
		// An instance may implement both protocols. Own it only once, and
		// register cleanup before starting so partial initialization rolls back.
		var start, stop func(context.Context) error
		if component, ok := instance.Value.(core.Lifecycle); ok {
			start, stop = component.Start, component.Stop
		} else {
			if p, ok := instance.Value.(pluginkit.Preparer); ok {
				start = p.Prepare
			}
			if c, ok := instance.Value.(pluginkit.Closer); ok {
				stop = c.Close
			}
		}
		if stop != nil {
			defer func() {
				if err := stop(cleanup); err != nil {
					out = errors.Join(out, fmt.Errorf("stop %s: %w", instance.ID, err))
				}
			}()
		}
		if start != nil {
			if err := start(ctx); err != nil {
				return fmt.Errorf("start %s: %w", instance.ID, err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return work()
}
