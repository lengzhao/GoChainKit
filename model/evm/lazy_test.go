package evm_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
)

// Writes are a minimal diff against the parent, and non-native namespace
// entries outside the retained set are garbage-collected exactly as before.
func TestLazyExecutionDiffAndNamespaceCleanup(t *testing.T) {
	e, genesis, _ := setup(t)
	parent := map[string][]byte{}
	for k, v := range genesis {
		parent[k] = v
	}
	hashKey := func(n uint64) string { return "model/evm/hash/" + string(binary.BigEndian.AppendUint64(nil, n)) }
	parent["model/evm/zz-garbage"] = []byte{1}
	parent["model/evm/d"] = []byte{2}                  // on the path to db/, not inside it
	parent["model/evm/hash/short"] = []byte{3}         // malformed hash key
	parent[hashKey(500)] = bytes.Repeat([]byte{4}, 32) // outside the window
	parent["unrelated/key"] = []byte{5}
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	tx := signed(t, e, 0, &to, nil, 21000, 1)
	tr, err := e.ExecuteInContext(context.Background(), modeltest.Reader(parent), []core.Transaction{tx}, execution{1})
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range tr.Writes {
		if old, ok := parent[k]; ok && bytes.Equal(old, v) {
			t.Fatalf("unchanged key exported: %q", k)
		}
	}
	want := map[string]bool{"model/evm/zz-garbage": true, "model/evm/d": true, "model/evm/hash/short": true, hashKey(500): true}
	for _, k := range tr.Deletes {
		if !want[k] {
			t.Fatalf("unexpected deletion %q", k)
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Fatalf("garbage retained: %v", want)
	}
	native := 0
	for k := range tr.Writes {
		if strings.HasPrefix(k, "model/evm/db/") {
			native++
		}
	}
	if native == 0 {
		t.Fatal("no native writes")
	}
}

type faultyReader struct {
	modeltest.Reader
	fail string
}

var errDisk = errors.New("disk fault")

func (r faultyReader) Get(ctx context.Context, k []byte) ([]byte, error) {
	if strings.HasPrefix(string(k), r.fail) {
		return nil, errDisk
	}
	return r.Reader.Get(ctx, k)
}

// A parent read fault inside geth must not be swallowed as "absent".
func TestLazyParentFaultSurfaces(t *testing.T) {
	e, genesis, from := setup(t)
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	tx := signed(t, e, 0, &to, nil, 21000, 1)
	_, err := e.ExecuteInContext(context.Background(), faultyReader{modeltest.Reader(genesis), "model/evm/db/"}, []core.Transaction{tx}, execution{1})
	if !errors.Is(err, errDisk) {
		t.Fatalf("execution fault hidden: %v", err)
	}
	if _, err = e.Account(context.Background(), faultyReader{modeltest.Reader(genesis), "model/evm/db/"}, from); !errors.Is(err, errDisk) {
		t.Fatalf("query fault hidden: %v", err)
	}
}
