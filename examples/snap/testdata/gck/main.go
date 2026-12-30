package main

import (
	"context"
	"fmt"
	b "github.com/lengzhao/GoChainKit/cap/asset"
	q "github.com/lengzhao/GoChainKit/cap/query/account"
	s "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	ed "github.com/lengzhao/GoChainKit/keystore/ed25519"
	a "github.com/lengzhao/GoChainKit/model/account"
	w "github.com/lengzhao/GoChainKit/wallet/account"
	"os"
	"reflect"
	"strings"
)

func must(e error) {
	if e != nil {
		panic(e)
	}
}
func main() {
	var data, address string
	_, e := fmt.Fscan(os.Stdin, &data, &address)
	must(e)
	t, e := w.DecodeSigned(q.Signed{Data: data, Shard: 1})
	must(e)
	var to b.Address
	for i := range to {
		to[i] = 5
	}
	if !reflect.DeepEqual(t.Call, a.TransferCall(to, b.Units(17))) || t.Nonce != 256 || t.MaxFee != b.Units(3) || !t.Allowance.IsZero() || fmt.Sprintf("%x", t.Sender()) != address {
		panic("wrong transfer")
	}
	chain := core.ID(strings.Repeat("A", 32))
	verify := func() error {
		p, e := t.SigningPayload()
		must(e)
		return (ed.Verifier{}).Verify(context.Background(), s.PublicKey{Algorithm: ed.Algorithm, Bytes: t.PublicKey}, a.Domain(chain), p, t.Signature)
	}
	must(verify())
	tx, e := a.Wrap(t, chain)
	must(e)
	t.Nonce++
	if verify() == nil {
		panic("tamper accepted")
	}
	fmt.Printf("%x", []byte(tx.ID()))
}
