package account

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"maps"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
)

type electionChain struct {
	t     *testing.T
	e     *Engine
	env   blockEnv
	state modeltest.Reader
	keys  map[string]ed25519.PrivateKey
	nonce map[string]uint64
}

func staker(name string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("staker/" + name))
	return ed25519.NewKeyFromSeed(seed[:])
}

func addrOf(k ed25519.PrivateKey) assetcap.Address { return Transaction{}.withKey(k).Sender() }

// tx signs an election transaction of name with the next nonce.
func (c *electionChain) tx(name string, raw Transaction) core.Transaction {
	c.t.Helper()
	c.nonce[name]++
	raw.Nonce, raw.MaxFee = c.nonce[name], assetcap.Units(raw.GasLimit)
	if call, ok := raw.Native(); ok && call.Method == "Register" {
		c.prove(name, &raw, signerKey(strings.TrimPrefix(string(call.Args.(*system.CandidatePayload).Candidate.Member.ID), "node-")))
	}
	return signed(c.t, c.e, c.keys[name], raw)
}

// txBy is tx with the registration proof signed by member instead.
func (c *electionChain) txBy(name string, raw Transaction, member ed25519.PrivateKey) core.Transaction {
	c.t.Helper()
	c.nonce[name]++
	raw.Nonce, raw.MaxFee = c.nonce[name], assetcap.Units(raw.GasLimit)
	c.prove(name, &raw, member)
	return signed(c.t, c.e, c.keys[name], raw)
}

// prove has member sign raw's registration for account name on this chain.
func (c *electionChain) prove(name string, raw *Transaction, member ed25519.PrivateKey) {
	c.t.Helper()
	raw.PublicKey = c.keys[name].Public().(ed25519.PublicKey)
	raw.Shard = ShardID(c.e.shard.ID)

	if err := proveCandidate(raw, context.Background(), gcked.Key(member), c.e.Chain()); err != nil {
		c.t.Fatal(err)
	}
}

// run executes txs as one block at the current slot;
// on success the state advances and the slot moves on.
func (c *electionChain) run(txs ...core.Transaction) ([]core.Receipt, error) {
	c.t.Helper()
	tr, err := c.e.ExecuteInContext(context.Background(), c.state, txs, c.env)
	if err != nil {
		for _, tx := range txs {
			c.nonce[c.name(tx)]--
		}
		return nil, err
	}
	next := maps.Clone(c.state)
	maps.Copy(next, tr.Writes)
	for _, k := range tr.Deletes {
		delete(next, k)
	}
	c.state = next
	c.env.block.Slot++
	c.env.height++
	return tr.Receipts, nil
}

func (c *electionChain) name(tx core.Transaction) string {
	t, _ := Unwrap(tx)
	for n, k := range c.keys {
		if addrOf(k) == t.Sender() {
			return n
		}
	}
	return ""
}

func editArgs[T any](tx *Transaction, edit func(*T)) {
	v, ok := tx.Native()
	if !ok {
		panic("expected native call")
	}
	edit(v.Args.(*T))
	p, err := v.Encode()
	if err != nil {
		panic(err)
	}
	tx.Call = p
}
func proveCandidate(tx *Transaction, ctx context.Context, signer signcap.Signer, chain core.ID) error {
	v, ok := tx.Native()
	if !ok {
		return fmt.Errorf("expected candidate call")
	}
	if err := v.SignCandidate(ctx, signer, chain, gcked.Verifier{}); err != nil {
		return err
	}
	p, err := v.Encode()
	tx.Call = p
	return err
}

func isReceiver(m shardcap.Envelope, want string) bool {
	name, _, err := system.Receiver(m)
	return err == nil && name == want
}
