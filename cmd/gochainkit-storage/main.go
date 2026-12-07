// gochainkit-storage runs offline ledger maintenance: format migration and the
// full integrity audit. The node must be stopped; Bolt holds an exclusive lock.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/lengzhao/GoChainKit/assembly"
	_ "github.com/lengzhao/GoChainKit/plugins/all"
	"github.com/lengzhao/GoChainKit/plugins/storage"
	"github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/pluginkit/build"
)

const usage = `Usage:
  gochainkit-storage migrate --db PATH
      Convert a format-2 Bolt ledger to format 3 in place. The result is
      written to PATH.migrating and verified, then PATH is kept as PATH.bak.
  gochainkit-storage verify --config NODE.yaml [--ledger ledger]
      Open the ledger described by the node configuration and re-derive every
      stored block (state tree, commitment, records). It does not modify an
      existing ledger; point it at the real data path.`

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
	case "migrate":
		db := flags.String("db", "", "Bolt ledger file")
		if err := flags.Parse(args[1:]); err != nil || *db == "" || flags.NArg() != 0 {
			return usageError{errors.New("migrate requires --db")}
		}
		return migrate(ctx, *db, out)
	case "verify":
		config := flags.String("config", "", "node configuration")
		ledger := flags.String("ledger", "ledger", "ledger plugin id in the configuration")
		if err := flags.Parse(args[1:]); err != nil || *config == "" || flags.NArg() != 0 {
			return usageError{errors.New("verify requires --config")}
		}
		return verify(ctx, *config, *ledger, out)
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
	report, err := storage.MigrateFormat2(ctx, src, dst)
	if err != nil {
		return fmt.Errorf("migration failed (source untouched, partial output in %s): %w", tmp, err)
	}
	if err := os.Rename(path, bak); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("%w (original is at %s)", err, bak)
	}
	_, err = fmt.Fprintf(out, "migrated %s to format 3: %d blocks, %d branch records, %d tree nodes\noriginal kept at %s; run `gochainkit-storage verify --config <node.yaml>` before deleting it\n",
		path, report.Blocks, report.Branches, report.Nodes, bak)
	return err
}

type auditable interface {
	Start(context.Context) error
	Stop(context.Context) error
	VerifyAll(context.Context) error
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
	ledger, _, err := build.Build[auditable](ctx, cfg.Plugins, ledgerID)
	if err != nil {
		return fmt.Errorf("building ledger %q: %w", ledgerID, err)
	}
	if err := ledger.Start(ctx); err != nil {
		return fmt.Errorf("opening ledger: %w", err)
	}
	verr := ledger.VerifyAll(ctx)
	if err := errors.Join(verr, ledger.Stop(ctx)); err != nil {
		return fmt.Errorf("verification failed: %w", err)
	}
	_, err = fmt.Fprintln(out, "ledger verified: every stored block re-derived and its state tree checked")
	return err
}
