package main

// inspect (S5x drill): offline, read-only check of a stopped node's ledger
// against a record taken while it ran. It re-derives every stored block
// (VerifyAll), then checks that the recorded final block is on the persisted
// canonical chain at its height and that every recorded final transaction
// is persisted in the recorded block with the recorded receipt bytes.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/node/assembly"
	"github.com/lengzhao/pluginkit/build"
)

// buildCommit is set by the drill build; inspect refuses records written by
// another commit or format.
var buildCommit = "dev"

const recordFormat = "s5x-record/2"

type inspectRecord struct {
	Format       string `json:"format"`
	Commit       string `json:"commit"`
	FinalHeight  uint64 `json:"finalHeight"`
	FinalBlockID string `json:"finalBlockId"`
	FinalSuccess map[string]struct {
		BlockID string `json:"blockId"`
		Receipt []byte `json:"receipt"`
	} `json:"finalSuccess"`
}

func inspect(ctx context.Context, path, ledgerID, recordPath string, out io.Writer) error {
	raw, err := os.ReadFile(recordPath)
	if err != nil {
		return err
	}
	var rec inspectRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return fmt.Errorf("record: %w", err)
	}
	if rec.Format != recordFormat || rec.Commit != buildCommit {
		return fmt.Errorf("record version mismatch: format %q commit %q, inspect expects %q commit %q", rec.Format, rec.Commit, recordFormat, buildCommit)
	}
	if rec.FinalBlockID == "" {
		return fmt.Errorf("record has no final block")
	}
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
	var report string
	failed := false
	err = runMaintenance(ctx, result, func() error {
		if err := ledger.VerifyAll(ctx); err != nil {
			return err
		}
		head, err := ledger.Head(ctx)
		if err != nil {
			return err
		}
		index, ok := ledger.(chaincap.AncestorIndex)
		if !ok {
			return fmt.Errorf("ledger has no height index")
		}
		txs, ok := ledger.(core.TransactionStore)
		if !ok {
			return fmt.Errorf("ledger has no transaction index")
		}
		chain, ok := ledger.(core.ChainStore)
		if !ok {
			return fmt.Errorf("ledger has no receipts")
		}
		headHeight, err := index.LedgerHeight(ctx, head)
		if err != nil {
			return err
		}
		finalOK := false
		if id, err := index.AncestorAt(ctx, head, rec.FinalHeight); err == nil {
			finalOK = hex.EncodeToString([]byte(id)) == rec.FinalBlockID
		}
		same, receipts := 0, 0
		for tid, want := range rec.FinalSuccess {
			idb, err := hex.DecodeString(tid)
			if err != nil {
				continue
			}
			c, err := txs.Transaction(ctx, core.ID(string(idb)))
			if err != nil || hex.EncodeToString([]byte(c.BlockID)) != want.BlockID {
				continue
			}
			same++
			if r, err := chain.Receipt(ctx, core.ID(string(idb))); err == nil && bytes.Equal(r.Data, want.Receipt) {
				receipts++
			}
		}
		failed = !finalOK || same != len(rec.FinalSuccess) || receipts != len(rec.FinalSuccess)
		report = fmt.Sprintf("offline: every stored block re-derived; head height %d; recorded final block at %d on the persisted canonical chain: %v; "+
			"final success transfers in the recorded block %d/%d, same receipt %d/%d", headHeight, rec.FinalHeight, finalOK, same, len(rec.FinalSuccess), receipts, len(rec.FinalSuccess))
		return nil
	})
	if err != nil {
		return fmt.Errorf("inspection failed: %w", err)
	}
	if _, err := fmt.Fprintln(out, report); err != nil {
		return err
	}
	if failed {
		return fmt.Errorf("inspection: ledger differs from the record")
	}
	return nil
}
