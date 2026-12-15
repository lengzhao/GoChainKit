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
	_ "github.com/lengzhao/GoChainKit/api/transactions"
	_ "github.com/lengzhao/GoChainKit/builder"
	_ "github.com/lengzhao/GoChainKit/builder/selector"
	"github.com/lengzhao/GoChainKit/cap/chain"
	_ "github.com/lengzhao/GoChainKit/consensus"
	"github.com/lengzhao/GoChainKit/core"
	_ "github.com/lengzhao/GoChainKit/keystore"
	_ "github.com/lengzhao/GoChainKit/keystore/ed25519"
	_ "github.com/lengzhao/GoChainKit/keystore/secret"
	_ "github.com/lengzhao/GoChainKit/keystore/signer"
	_ "github.com/lengzhao/GoChainKit/mempool"
	_ "github.com/lengzhao/GoChainKit/model/account"
	_ "github.com/lengzhao/GoChainKit/model/bitcoin"
	_ "github.com/lengzhao/GoChainKit/model/bitcoin/adapter"
	_ "github.com/lengzhao/GoChainKit/model/evm"
	_ "github.com/lengzhao/GoChainKit/model/evm/adapter"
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
	_ "github.com/lengzhao/GoChainKit/replication/neighbor" // shard ledgers resolve neighbor references
	_ "github.com/lengzhao/GoChainKit/replication/materializer"
	storage "github.com/lengzhao/GoChainKit/storage"
	_ "github.com/lengzhao/GoChainKit/storage/admin"
	_ "github.com/lengzhao/GoChainKit/storage/archive"
	"github.com/lengzhao/GoChainKit/storage/backend"

	_ "github.com/lengzhao/GoChainKit/storage/journal"
	"github.com/lengzhao/pluginkit/build"
)

const usage = `Usage:
  gochainkit-storage backup --socket /private/path/admin.sock --out FILE
      Export a running node snapshot (alias: export); never overwrite FILE.
  gochainkit-storage import --config NODE.yaml --in FILE --db NEW_PATH [--ledger ledger]
      Restore and fully audit a snapshot (alias: restore) into a new database.
  gochainkit-storage migrate --db PATH
      Convert a format-2, 3 or 4 Bolt ledger to format 5 in place. The
      result is written to PATH.migrating, then PATH is kept as PATH.bak.
  gochainkit-storage verify --config NODE.yaml [--ledger ledger]
      Open the ledger described by the node configuration and re-derive every
      stored block (state tree, commitment, records). It does not modify an
      existing ledger; point it at the real data path.
  gochainkit-storage inspect --config NODE.yaml --record FILE [--ledger ledger]
      S5x drill: verify a stopped node's ledger offline, then check a recorded
      final block and final transactions (block and receipt) against it.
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

	case "migrate":
		db := flags.String("db", "", "Bolt ledger file")
		if err := flags.Parse(args[1:]); err != nil || *db == "" || flags.NArg() != 0 {
			return usageError{errors.New("migrate requires --db")}
		}
		return migrate(ctx, *db, out)
	case "inspect":
		config := flags.String("config", "", "node configuration")
		ledger := flags.String("ledger", "ledger", "ledger plugin id in the configuration")
		record := flags.String("record", "", "record JSON (finalHeight, finalBlockId, finalSuccess)")
		if err := flags.Parse(args[1:]); err != nil || *config == "" || *record == "" || flags.NArg() != 0 {
			return usageError{errors.New("inspect requires --config and --record")}
		}
		return inspect(ctx, *config, *ledger, *record, out)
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

// migrate never modifies the source until a verified copy exists; on any
// failure the source is untouched and the partial copy is left for inspection.
func migrate(ctx context.Context, path string, out io.Writer) error {
	tmp, bak := path+".migrating", path+".bak"
	for _, p := range []string{tmp, bak} {
		if _, err := os.Lstat(p); err == nil {
			return fmt.Errorf("%s already exists; remove it after inspection", p)
		}
	}
	if _, err := os.Stat(path); err != nil {
		return err
	}
	src, err := backend.NewBolt(backend.BoltConfig{Path: path})
	if err != nil {
		return err
	}
	dst, err := backend.NewBolt(backend.BoltConfig{Path: tmp})
	if err != nil {
		return err
	}
	report, err := storage.Migrate(ctx, src, dst)
	if err != nil {
		return fmt.Errorf("migration failed (source untouched, partial output in %s): %w", tmp, err)
	}
	if err := os.Rename(path, bak); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("%w (original is at %s)", err, bak)
	}
	_, err = fmt.Fprintf(out, "migrated %s from format %s to format 5: %d converted states, %d branch records checked and dropped, %d tree nodes, %d branch links\noriginal kept at %s; run `gochainkit-storage verify --config <node.yaml>` before deleting it\n",
		path, report.From, report.Blocks, report.Branches, report.Nodes, report.Links, bak)
	return err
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
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	cfg, err := assembly.Decode(file)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	ledger, result, err := build.Build[auditable](ctx, cfg.Plugins, ledgerID)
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
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	cfg, err := assembly.Decode(file)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	ledger, result, err := build.Build[interface {
		Start(context.Context) error
		Stop(context.Context) error
		Prune(context.Context, uint64) error
	}](ctx, cfg.Plugins, ledgerID)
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
	var started []core.Lifecycle
	defer func() {
		for i := len(started) - 1; i >= 0; i-- {
			out = errors.Join(out, started[i].Stop(context.WithoutCancel(ctx)))
		}
	}()
	for _, instance := range result.Instances {
		if component, ok := instance.Value.(core.Lifecycle); ok {
			if err := component.Start(ctx); err != nil {
				return fmt.Errorf("start %s: %w", instance.ID, err)
			}
			started = append(started, component)
		}
	}
	return work()
}
