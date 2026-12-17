package shard

import (
	"bytes"
	"crypto/sha256"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
)

func ids(n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		h := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		out[i] = h[:]
	}
	return out
}

func TestMerkleProofsAllSizes(t *testing.T) {
	if MerkleRoot(nil) != nil {
		t.Fatal("empty outbox must commit to nil")
	}
	for n := 1; n <= 33; n++ {
		leaves := ids(n)
		root := MerkleRoot(leaves)
		for i := range leaves {
			path, err := MerkleProof(leaves, i)
			if err != nil {
				t.Fatal(err)
			}
			if !VerifyMerkle(root, leaves[i], uint32(i), uint32(n), path) {
				t.Fatalf("n=%d i=%d: valid proof rejected", n, i)
			}
			// Wrong leaf, index, total, path or root must all fail.
			other := leaves[(i+1)%n]
			if n > 1 && VerifyMerkle(root, other, uint32(i), uint32(n), path) {
				t.Fatalf("n=%d i=%d: wrong leaf accepted", n, i)
			}
			if n > 1 && VerifyMerkle(root, leaves[i], uint32((i+1)%n), uint32(n), path) {
				t.Fatalf("n=%d i=%d: wrong index accepted", n, i)
			}
			if VerifyMerkle(root, leaves[i], uint32(i), uint32(n+1), path) && n > 1 {
				// a different total may coincide only when the shape is identical
				if p2, _ := MerkleProof(append(leaves, leaves[0]), i); len(p2) != len(path) {
					t.Fatalf("n=%d i=%d: wrong total accepted", n, i)
				}
			}
			if len(path) > 0 {
				bad := append([][]byte(nil), path...)
				bad[0] = bytes.Repeat([]byte{1}, 32)
				if VerifyMerkle(root, leaves[i], uint32(i), uint32(n), bad) {
					t.Fatalf("n=%d i=%d: tampered path accepted", n, i)
				}
				if VerifyMerkle(root, leaves[i], uint32(i), uint32(n), path[:len(path)-1]) {
					t.Fatalf("n=%d i=%d: short path accepted", n, i)
				}
			}
		}
	}
	// A leaf hash is not a valid interior node (domain separation).
	leaves := ids(2)
	root := MerkleRoot(leaves)
	if VerifyMerkle(root, root, 0, 1, nil) {
		t.Fatal("root accepted as a single leaf")
	}
}

func TestMessageEncodingAndID(t *testing.T) {
	m := Message{Src: 1, Dst: 2, Seq: 7, From: [32]byte{1}, To: [32]byte{2}, Amount: assetcap.Units(9), TxID: bytes.Repeat([]byte{3}, 32)}
	got, err := DecodeMessage(m.Encode())
	if err != nil || !bytes.Equal(got.Encode(), m.Encode()) {
		t.Fatal(got, err)
	}
	a, b := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	if bytes.Equal(m.ID(a), m.ID(b)) {
		t.Fatal("message ID must bind the platform")
	}
	for _, bad := range []Message{{Src: 1, Dst: 1, Seq: 1, Amount: assetcap.Units(1), TxID: a}, {Src: 1, Dst: 2, Amount: assetcap.Units(1), TxID: a}, {Src: 1, Dst: 2, Seq: 1, TxID: a}, {Src: 1, Dst: 2, Seq: 1, Amount: assetcap.Units(1)}} {
		if bad.Validate() == nil {
			t.Fatalf("invalid message accepted: %+v", bad)
		}
	}
	if _, err := DecodeMessage(m.Encode()[1:]); err == nil {
		t.Fatal("truncated message decoded")
	}
}
