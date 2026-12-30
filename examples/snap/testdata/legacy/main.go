// The archived v3 JSON format predates account v1. Keep it test-only.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	s "github.com/lengzhao/GoChainKit/cap/signer"
	ed "github.com/lengzhao/GoChainKit/keystore/ed25519"
	w "github.com/lengzhao/GoChainKit/wallet/account"
)

func main() {
	var data, address string
	if _, err := fmt.Fscan(os.Stdin, &data, &address); err != nil {
		panic(err)
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		panic(err)
	}
	var tx struct {
		Shard, Nonce         uint64
		To                   [32]byte
		Amount, Fee          uint64
		PublicKey, Signature []byte
	}
	if err := json.Unmarshal(raw, &tx); err != nil {
		panic(err)
	}
	canonical, err := json.Marshal(tx)
	if err != nil || !bytes.Equal(canonical, raw) || w.Address(tx.PublicKey) != address || tx.Nonce != 256 || tx.Shard != 1 || tx.Amount != 17 || tx.Fee != 3 || fmt.Sprintf("%x", tx.To) != strings.Repeat("05", 32) {
		panic("wrong legacy transfer")
	}
	domain := s.Domain{Chain: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", Purpose: "account/tx", Version: "3"}
	proof := tx.Signature
	tx.Signature = nil
	verify := func() error {
		payload, err := json.Marshal(tx)
		if err != nil {
			panic(err)
		}
		return (ed.Verifier{}).Verify(context.Background(), s.PublicKey{Algorithm: ed.Algorithm, Bytes: tx.PublicKey}, domain, payload, proof)
	}
	if err := verify(); err != nil {
		panic(err)
	}
	tx.Amount++
	if verify() == nil {
		panic("tamper accepted")
	}
	fmt.Printf("%x", sha256.Sum256(append([]byte("gochainkit/account/tx/v3\x00"+string(domain.Chain)), raw...)))
}
