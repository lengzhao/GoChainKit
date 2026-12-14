package shard

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

func fill(b byte) (out [32]byte) {
	for i := range out {
		out[i] = b
	}
	return
}

// layout7 is shard 1 of a seven-shard binary tree: neighbors 0, 3 and 4.
func layout7() *Layout {
	return &Layout{Platform: fill(0xaa), Shard: 1, Neighbors: []uint32{0, 3, 4}, Delay: 30, BucketLimits: []uint32{4, 4, 4},
		Genesis: []core.ID{core.ID(string(bytes.Repeat([]byte{10}, 32))), core.ID(string(bytes.Repeat([]byte{13}, 32))), core.ID(string(bytes.Repeat([]byte{14}, 32)))}}
}

func transfer(next uint32, amount uint64) Transfer {
	return Transfer{Origin: 1, OriginTx: fill(byte(amount)), From: fill(1), To: fill(2), Dst: 6, Amount: amount, NextHop: next}
}

func TestTransferEncodingVector(t *testing.T) {
	tr := Transfer{Origin: 3, OriginTx: fill(7), From: fill(1), To: fill(2), Dst: 6, Amount: 100, NextHop: 1}
	enc := tr.Encode()
	if len(enc) != TransferSize || hex.EncodeToString(enc[:4]) != "00000003" || hex.EncodeToString(enc[100:]) != "000000060000000000000064"+"00000001" {
		t.Fatalf("encoding %x", enc)
	}
	back, e := DecodeTransfer(enc)
	if e != nil || back != tr {
		t.Fatal("round trip", e)
	}
	if got := hex.EncodeToString(tr.ID(fill(0xaa))); got != transferVector {
		t.Fatalf("transfer ID %s, want %s", got, transferVector)
	}
	if bytes.Equal(tr.ID(fill(0xaa)), tr.ID(fill(0xab))) {
		t.Fatal("transfer ID ignores the platform")
	}
	if _, e = DecodeTransfer(enc[1:]); e == nil {
		t.Fatal("short encoding accepted")
	}
	for _, bad := range []Transfer{{Origin: 1, Dst: 2}, {Origin: 2, Dst: 2, Amount: 1}} {
		if _, e = DecodeTransfer(bad.Encode()); e == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestBucketsAndOutboxVector(t *testing.T) {
	l := layout7()
	if e := l.Validate(); e != nil {
		t.Fatal(e)
	}
	empty, e := l.Buckets(nil)
	if e != nil || len(empty) != 3 || empty[1].NextHop != 3 || empty[2].Transfers != nil {
		t.Fatalf("empty buckets %+v %v", empty, e)
	}
	root, e := l.OutboxRoot(0, empty)
	if e != nil || hex.EncodeToString(root) != emptyOutboxVector {
		t.Fatalf("empty outbox %x %v", root, e)
	}
	// Empty buckets still commit to platform, shard and height.
	if other, _ := l.OutboxRoot(1, empty); bytes.Equal(other, root) {
		t.Fatal("empty outbox ignores the height")
	}
	full, e := l.Buckets([]Transfer{transfer(3, 1), transfer(0, 2), transfer(3, 3)})
	if e != nil || len(full[1].Transfers) != 2 || full[1].Transfers[1].Amount != 3 || len(full[0].Transfers) != 1 || len(full[2].Transfers) != 0 {
		t.Fatalf("buckets %+v %v", full, e)
	}
	root, e = l.OutboxRoot(100, full)
	if e != nil || hex.EncodeToString(root) != fullOutboxVector {
		t.Fatalf("outbox %x %v", root, e)
	}
	if _, e = l.Buckets([]Transfer{transfer(2, 1)}); e == nil || !strings.Contains(e.Error(), "not a neighbor") {
		t.Fatalf("non-neighbor hop: %v", e)
	}
	if _, e = l.Buckets([]Transfer{transfer(3, 1), transfer(3, 2), transfer(3, 3), transfer(3, 4), transfer(3, 5)}); e == nil {
		t.Fatal("bucket limit not enforced")
	}
	if _, e = l.BucketHashes(100, full[:2]); e == nil {
		t.Fatal("missing bucket accepted")
	}
	swapped := []Bucket{full[1], full[0], full[2]}
	if _, e = l.BucketHashes(100, swapped); e == nil {
		t.Fatal("misordered buckets accepted")
	}
	none := &Layout{Platform: fill(1), Delay: 1}
	if r, e := none.OutboxRoot(5, nil); e != nil || r != nil {
		t.Fatal("a shard without neighbors commits nothing")
	}
}

func TestVerifyBucketCompleteness(t *testing.T) {
	src := layout7()
	buckets, _ := src.Buckets([]Transfer{transfer(3, 1), transfer(0, 2), transfer(3, 3)})
	hashes, _ := src.BucketHashes(100, buckets)
	root := MerkleRoot(hashes)
	proof := func(i int) BucketProof {
		path, _ := MerkleProof(hashes, i)
		return BucketProof{Transfers: buckets[i].Transfers, Path: path}
	}
	for i, dst := range src.Neighbors {
		if e := VerifyBucket(src.Platform, 1, src.Neighbors, 100, dst, root, proof(i)); e != nil {
			t.Fatalf("bucket for %d (%d transfers): %v", dst, len(buckets[i].Transfers), e)
		}
	}
	p3 := proof(1)
	tamper := map[string]func() error{
		"drop": func() error {
			p := p3
			p.Transfers = p.Transfers[:1]
			return VerifyBucket(src.Platform, 1, src.Neighbors, 100, 3, root, p)
		},
		"add": func() error {
			p := p3
			p.Transfers = append(append([]Transfer{}, p.Transfers...), transfer(3, 9))
			return VerifyBucket(src.Platform, 1, src.Neighbors, 100, 3, root, p)
		},
		"reorder": func() error {
			p := p3
			p.Transfers = []Transfer{p.Transfers[1], p.Transfers[0]}
			return VerifyBucket(src.Platform, 1, src.Neighbors, 100, 3, root, p)
		},
		"forged empty": func() error {
			p := p3
			p.Transfers = nil
			return VerifyBucket(src.Platform, 1, src.Neighbors, 100, 3, root, p)
		},
		"wrong receiver": func() error { return VerifyBucket(src.Platform, 1, src.Neighbors, 100, 4, root, p3) },
		"not neighbor":   func() error { return VerifyBucket(src.Platform, 1, src.Neighbors, 100, 2, root, p3) },
		"wrong height":   func() error { return VerifyBucket(src.Platform, 1, src.Neighbors, 101, 3, root, p3) },
		"wrong platform": func() error { return VerifyBucket(fill(0xab), 1, src.Neighbors, 100, 3, root, p3) },
		"wrong source":   func() error { return VerifyBucket(src.Platform, 2, []uint32{0, 3, 4}, 100, 3, root, p3) },
		"wrong total":    func() error { return VerifyBucket(src.Platform, 1, []uint32{0, 3}, 100, 3, root, p3) },
		"changed dst": func() error {
			p := p3
			p.Transfers = append([]Transfer{}, p.Transfers...)
			p.Transfers[0].Dst = 5
			return VerifyBucket(src.Platform, 1, src.Neighbors, 100, 3, root, p)
		},
		"bad path": func() error {
			p := p3
			p.Path = [][]byte{p.Path[0]}
			return VerifyBucket(src.Platform, 1, src.Neighbors, 100, 3, root, p)
		},
	}
	for name, f := range tamper {
		if f() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestLayoutValidateAndBinding(t *testing.T) {
	base := layout7()
	for name, change := range map[string]func(*Layout){
		"delay":  func(l *Layout) { l.Delay = 0 },
		"order":  func(l *Layout) { l.Neighbors = []uint32{3, 0, 4} },
		"dup":    func(l *Layout) { l.Neighbors = []uint32{0, 0, 4} },
		"self":   func(l *Layout) { l.Neighbors = []uint32{0, 1, 4} },
		"limits": func(l *Layout) { l.BucketLimits = l.BucketLimits[:2] },
		"genesis": func(l *Layout) {
			l.Genesis = append([]core.ID{}, l.Genesis[:2]...)
			l.Genesis = append(l.Genesis, "short")
		},
	} {
		l := layout7()
		change(l)
		if l.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for name, change := range map[string]func(*Layout){
		"platform":  func(l *Layout) { l.Platform[0] = 1 },
		"shard":     func(l *Layout) { l.Shard = 2 },
		"delay":     func(l *Layout) { l.Delay = 1 },
		"neighbors": func(l *Layout) { l.Neighbors = []uint32{0, 3} },
		"limits":    func(l *Layout) { l.BucketLimits[2] = 5 },
	} {
		l := layout7()
		change(l)
		if bytes.Equal(l.Binding(), base.Binding()) {
			t.Errorf("%s did not change the binding", name)
		}
	}
	l := layout7()
	l.Genesis[0] = core.ID(string(bytes.Repeat([]byte{99}, 32)))
	if !bytes.Equal(l.Binding(), base.Binding()) {
		t.Error("neighbor genesis must stay out of the binding")
	}
	if errors.Is(errors.New("x"), ErrUnavailable) || base.Index(3) != 1 || base.Index(2) != -1 {
		t.Fatal("index")
	}
}

const (
	transferVector    = "1bc58968c7f15ed9ee45a608dc1e2bf35d161f03b404ebc53997cc989a534dc3"
	emptyOutboxVector = "1365df41c59b2f6e8f0871844bd129da3f273f5897c57a9d0a7ed67651c43126"
	fullOutboxVector  = "fdd9575dcdc3cdebea38677667db210e9fdf0037073ea75ce87c042928f2ced9"
)
