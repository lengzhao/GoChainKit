package integration

import (
	"bufio"
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/core"
	pow "github.com/lengzhao/GoChainKit/protocol/powkv"
)

func TestPoWNodeKillAndRestart(t *testing.T) {
	p, err := pow.New(pow.Config{ChainID: "kill-restart", StateCommitment: "state-tree/v1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if dir := os.Getenv("GCK_KILL_NODE_DIR"); dir != "" {
		n := startPoWNode(t, p, dir)
		tx := signedPoW(t, p, 11, "durable")
		if err := n.pool.Add(ctx, tx); err != nil {
			t.Fatal(err)
		}
		minePoW(t, n, 2)
		head, err := n.ledger.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := n.ledger.Snapshot(ctx, head)
		if err != nil {
			t.Fatal(err)
		}
		root := snap.Root()
		if err := snap.Close(); err != nil {
			t.Fatal(err)
		}
		fmt.Printf("CHECKPOINT %x %x\n", string(head), string(root))
		time.Sleep(time.Hour)
		return
	}
	dir := filepath.Join(t.TempDir(), "node")
	cmd := exec.Command(os.Args[0], "-test.run=^TestPoWNodeKillAndRestart$")
	cmd.Env = append(os.Environ(), "GCK_KILL_NODE_DIR="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	checkpoint := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			if strings.HasPrefix(scanner.Text(), "CHECKPOINT ") {
				checkpoint <- strings.TrimPrefix(scanner.Text(), "CHECKPOINT ")
				return
			}
		}
		checkpoint <- ""
	}()
	var encoded string
	select {
	case encoded = <-checkpoint:
		if encoded == "" {
			t.Fatal("child exited before checkpoint")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("checkpoint timed out")
	}
	parts := strings.Fields(encoded)
	if len(parts) != 2 {
		t.Fatalf("invalid checkpoint: %q", encoded)
	}
	b, err := hex.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	n := startPoWNode(t, p, dir)
	head, err := n.ledger.Head(ctx)
	if err != nil || head != core.ID(b) {
		t.Fatalf("head after restart = %x, want %x: %v", string(head), b, err)
	}
	if _, err = n.ledger.Transaction(ctx, signedPoW(t, p, 11, "durable").ID()); err != nil {
		t.Fatalf("committed transaction missing: %v", err)
	}
	snap, err := n.ledger.Snapshot(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if fmt.Sprintf("%x", string(snap.Root())) != parts[1] {
		t.Fatal("state root changed across restart")
	}
	if _, err = core.ReadState(ctx, snap); err != nil {
		t.Fatalf("state unreadable after restart: %v", err)
	}
}
