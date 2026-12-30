package http

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/lengzhao/GoChainKit/api"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/protocol/kv"
	storage "github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/tests/signertest"
	"github.com/lengzhao/GoChainKit/tests/testledger"
)

// TestHTTPFloodOfDeferredTransactions submits far more never-executable
// transactions than the pool holds. They rotate through the bounded deferred
// share, out-of-window and replayed nonces are refused with 422, and honest
// executable transactions are still accepted.
func TestHTTPFloodOfDeferredTransactions(t *testing.T) {
	p, err := kv.New(kv.Config{ChainID: "flood"})
	if err != nil {
		t.Fatal(err)
	}
	l, err := testledger.Open(storage.KVDeps{Protocol: p})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10, MaxBytes: 1 << 20, MaxDeferred: 3, NonceWindow: 8}, mempool.Deps{Protocol: p, Ledger: l})
	if err != nil {
		t.Fatal(err)
	}
	q, err := api.New(api.Config{}, api.Deps{Protocol: p, Ledger: l, Pool: pool})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{}, Deps{Query: q})
	if err != nil {
		t.Fatal(err)
	}
	post := func(seed byte, nonce uint64) int {
		t.Helper()
		raw := kv.Transaction{ChainID: "flood", Nonce: nonce, Key: []byte("k"), Value: []byte{seed}}
		if err := raw.Sign(t.Context(), signertest.Local(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32)))); err != nil {
			t.Fatal(err)
		}
		tx, err := kv.WrapTransaction(raw)
		if err != nil {
			t.Fatal(err)
		}
		data, err := p.EncodeTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string][]byte{"data": data})
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, httptest.NewRequest("POST", "/v1/transactions", bytes.NewReader(body)))
		return w.Code
	}
	for seed := byte(1); seed <= 40; seed++ {
		if code := post(seed, 2+uint64(seed%7)); code != 202 {
			t.Fatal("deferred flood entry refused instead of rotating", seed, code)
		}
	}
	if code := post(200, 20); code != 422 {
		t.Fatal("nonce beyond window", code)
	}
	for seed := byte(100); seed < 110; seed++ {
		if code := post(seed, 1); code != 202 {
			t.Fatal("executable transaction blocked by flood", seed, code)
		}
	}
	if code := post(120, 1); code != 429 {
		t.Fatal("pool of executable entries must report capacity", code)
	}
	got, err := pool.Candidates(t.Context())
	if err != nil || len(got) != 10 {
		t.Fatal("deferred entries survived executable admissions", len(got), err)
	}
	for _, tx := range got {
		raw, _ := kv.UnwrapTransaction(tx)
		if raw.Nonce != 1 {
			t.Fatal("deferred entry kept over executable one")
		}
	}
}
