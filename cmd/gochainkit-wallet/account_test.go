package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/keystore"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/utxo/wallet"
)

type noClaims struct{}

func (noClaims) VerifySource(context.Context, uint32, []byte) (shardcap.Source, error) {
	return shardcap.Source{}, errors.New("no claims")
}

// fixture is a count-shard platform: one bound engine per shard and the
// Platform a wallet would load from the gateway.
type fixture struct {
	engines  []*account.Engine
	platform *Platform
}

func newFixture(t *testing.T, count uint32) *fixture {
	t.Helper()
	pid := bytes.Repeat([]byte{7}, 32)
	f := &fixture{platform: &Platform{Platform: hex.EncodeToString(pid), ShardCount: count}}
	for s := range count {
		network := account.ShardNetwork(pid, s)
		e, err := account.New(account.Config{Network: network, Signatures: gcked.Verifier{}, Shard: &account.ShardConfig{Platform: pid, ID: s, Count: count}, Verifier: noClaims{}})
		if err != nil {
			t.Fatal(err)
		}
		chain := core.ID("chain/" + network)
		if err = e.BindChain(chain); err != nil {
			t.Fatal(err)
		}
		f.engines = append(f.engines, e)
		f.platform.Shards = append(f.platform.Shards, PlatformShard{ID: s, Network: network, Chain: hex.EncodeToString([]byte(chain))})
	}
	if err := f.platform.check(); err != nil {
		t.Fatal(err)
	}
	return f
}

// keystoreWith creates an encrypted keystore holding one key whose address
// belongs to shard home; it returns the directory and the seed.
func keystoreWith(t *testing.T, p *Platform, id string, home uint32) (string, []byte) {
	t.Helper()
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "wallet-test-password")
	dir := filepath.Join(t.TempDir(), "keys")
	store, err := keystore.NewEncryptedFile(keystore.FileConfig{Directory: dir}, wallet.EnvironmentSecret{})
	if err != nil {
		t.Fatal(err)
	}
	for {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if p.Home(asset.AddressOf(pub)) != home {
			continue
		}
		if err = store.Create(context.Background(), keycap.ID(id), key); err != nil {
			t.Fatal(err)
		}
		return dir, bytes.Clone(key[:32])
	}
}

func openTestWallet(t *testing.T, dir, id string) *Wallet {
	t.Helper()
	store, err := keystore.NewEncryptedFile(keystore.FileConfig{Directory: dir}, wallet.EnvironmentSecret{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := openWallet(context.Background(), store, id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func addressOn(p *Platform, s uint32, tag byte) assetcap.Address {
	for i := uint64(1); ; i++ {
		var a assetcap.Address
		binary.BigEndian.PutUint64(a[:8], i)
		a[31] = tag
		if p.Home(a) == s {
			return a
		}
	}
}

func decodeSigned(t *testing.T, s Signed) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(s.Data)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestSignedTransactionsBindTheHomeShard: one signature under the sender's
// home shard chain; every other shard refuses it (421 for routing, signature
// failure for a forged Shard or a signature under another shard's chain).
func TestSignedTransactionsBindTheHomeShard(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, 3)
	dir, seed := keystoreWith(t, f.platform, "alice", 1)
	w := openTestWallet(t, dir, "alice")
	if f.platform.Home(w.Addr) != 1 {
		t.Fatal("key not on shard 1")
	}
	local := addressOn(f.platform, 1, 0xa1)
	signed, err := w.Sign(ctx, f.platform, w.Transfer(f.platform, local, 10, 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	if signed.Shard != 1 || signed.Kind != "transfer" {
		t.Fatalf("%+v", signed)
	}
	data := decodeSigned(t, signed)
	if bytes.Contains(data, seed) || strings.Contains(signed.Data, base64.StdEncoding.EncodeToString(seed)) {
		t.Fatal("private key in the signed transaction")
	}
	tx, err := f.engines[1].DecodeTransaction(data)
	if err != nil {
		t.Fatal("home shard rejects:", err)
	}
	if hex.EncodeToString([]byte(tx.ID())) != signed.ID {
		t.Fatal("ID differs from the node's")
	}
	for _, s := range []uint32{0, 2} {
		var wrong *account.WrongShardError
		if _, err = f.engines[s].DecodeTransaction(data); !errors.As(err, &wrong) || wrong.Expected != 1 {
			t.Fatalf("shard %d: %v", s, err)
		}
	}

	// Forging Shard to route elsewhere breaks the routing rule everywhere.
	var raw map[string]any
	_ = json.Unmarshal(data, &raw)
	for _, s := range []uint32{0, 2} {
		raw["Shard"] = s
		forged, _ := json.Marshal(raw)
		for k := range f.engines {
			if _, err = f.engines[k].DecodeTransaction(forged); err == nil {
				t.Fatalf("shard %d accepted Shard=%d", k, s)
			}
		}
	}

	// A signature under another shard's chain (stale or swapped platform
	// file) fails on the home shard: cross-shard signatures do not verify.
	swapped := *f.platform
	swapped.Shards = append([]PlatformShard(nil), f.platform.Shards...)
	swapped.Shards[1].Chain = f.platform.Shards[0].Chain
	bad, err := w.Sign(ctx, &swapped, w.Transfer(&swapped, local, 10, 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.engines[1].DecodeTransaction(decodeSigned(t, bad)); err == nil || errors.As(err, new(*account.WrongShardError)) {
		t.Fatal("signature under shard 0's chain accepted on shard 1:", err)
	}
	if _, err = f.engines[0].DecodeTransaction(decodeSigned(t, bad)); err == nil {
		t.Fatal("shard 0 accepted a transaction of a shard-1 sender")
	}

	// A recipient on another shard makes a cross-shard transfer.
	x := w.Transfer(f.platform, addressOn(f.platform, 2, 0xb2), 5, 1, 2)
	if x.Kind != account.KindXTransfer {
		t.Fatal("remote recipient not a cross-shard transfer")
	}
	xs, err := w.Sign(ctx, f.platform, x)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.engines[1].DecodeTransaction(decodeSigned(t, xs)); err != nil {
		t.Fatal(err)
	}
}

// fakePackage is a structurally valid contract package: Address only reads
// the manifest digest.
func fakePackage(t *testing.T) []byte {
	t.Helper()
	meta, _ := json.Marshal(map[string]string{"ManifestSHA256": strings.Repeat("ab", 32)})
	pkg := []byte("contract-artifact-v1\x00")
	pkg = binary.BigEndian.AppendUint32(pkg, uint32(len(meta)))
	pkg = append(pkg, meta...)
	return append(pkg, []byte("\x00asm wasm bytes")...)
}

// TestDeploySearchesSaltForHomeShard covers T-WS-5 on the wallet side: the
// derived contract address lands on the sender's shard and matches what
// the node derives from the signed transaction.
func TestDeploySearchesSaltForHomeShard(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, 4)
	dir, _ := keystoreWith(t, f.platform, "dev", 3)
	w := openTestWallet(t, dir, "dev")
	pkg := fakePackage(t)
	seen := map[assetcap.Address]bool{}
	for nonce := uint64(1); nonce <= 8; nonce++ {
		tx, addr, err := w.Deploy(f.platform, pkg, 1_000_000, 1_000_000, nonce)
		if err != nil {
			t.Fatal(err)
		}
		if f.platform.Home(addr) != 3 || seen[addr] {
			t.Fatalf("nonce %d: contract %x on shard %d (dup %v)", nonce, addr, f.platform.Home(addr), seen[addr])
		}
		seen[addr] = true
		var salt [32]byte
		copy(salt[:], tx.Salt)
		id, err := contract.Address(pkg, account.Deployment(f.platform.Shards[3].Network, w.Addr, nonce, salt))
		if err != nil {
			t.Fatal(err)
		}
		if a, _ := account.ContractAddress(id); a != addr {
			t.Fatal("wallet and node derive different addresses")
		}
		s, err := w.Sign(ctx, f.platform, tx)
		if err != nil || s.Shard != 3 || s.Kind != "deploy" {
			t.Fatal(s, err)
		}
	}
	call, err := w.Call(addressOn(f.platform, 3, 1), "Incr", []any{int64(5)}, 50_000, 50_000, 9)
	if err != nil {
		t.Fatal(err)
	}
	s, err := w.Sign(ctx, f.platform, call)
	if err != nil || s.Kind != "call" {
		t.Fatal(s, err)
	}
}

func TestParseArgs(t *testing.T) {
	for raw, want := range map[string]any{"int64:-5": int64(-5), "uint64:7": uint64(7), "string:a:b": "a:b", "bool:true": true} {
		got, err := parseArg(raw)
		if err != nil || got != want {
			t.Fatalf("%s: %v %v", raw, got, err)
		}
	}
	if b, err := parseArg("bytes:0aff"); err != nil || !bytes.Equal(b.([]byte), []byte{10, 255}) {
		t.Fatal(b, err)
	}
	for _, raw := range []string{"5", "int64:x", "float:1", "bytes:zz"} {
		if _, err := parseArg(raw); err == nil {
			t.Fatal(raw, "accepted")
		}
	}
}

// gatewayStub answers the gateway API for f; submissions are recorded and
// answered with status.
type gatewayStub struct {
	f         *fixture
	submitted [][]byte
	status    string
	nonce     uint64
}

func (g *gatewayStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v1/shards":
		var shards []map[string]any
		for _, s := range g.f.platform.Shards {
			shards = append(shards, map[string]any{"id": s.ID, "network": s.Network, "chain": s.Chain, "reachable": true})
		}
		json.NewEncoder(w).Encode(map[string]any{"platform": g.f.platform.Platform, "shardCount": g.f.platform.ShardCount, "shards": shards})
	case strings.HasPrefix(r.URL.Path, "/v1/accounts/"):
		json.NewEncoder(w).Encode(map[string]any{"address": strings.TrimPrefix(r.URL.Path, "/v1/accounts/"), "balance": "100", "nonce": jsonUint(g.nonce)})
	case r.URL.Path == "/v1/transactions" && r.Method == "POST":
		var in struct{ Data string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		data, _ := base64.StdEncoding.DecodeString(in.Data)
		var tx account.Transaction
		_ = json.Unmarshal(data, &tx)
		wrapped, err := g.f.engines[tx.Shard].DecodeTransaction(data)
		if err != nil {
			w.WriteHeader(422)
			io.WriteString(w, `{"error":{"code":"invalid_transaction"}}`)
			return
		}
		g.submitted = append(g.submitted, data)
		code := 202
		if g.status == "confirmed" {
			code = 200
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"id": hex.EncodeToString([]byte(wrapped.ID())), "status": g.status, "blockId": "bb"})
	default:
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"code":"not_found"}}`)
	}
}

func jsonUint(v uint64) string { b, _ := json.Marshal(v); return string(b) }

// TestOfflineSignThenSubmit drives the CLI: save the platform, sign offline
// with an explicit nonce (no network), submit the file; a resubmission of a
// confirmed transaction is reported as a duplicate.
func TestOfflineSignThenSubmit(t *testing.T) {
	f := newFixture(t, 2)
	dir, _ := keystoreWith(t, f.platform, "bob", 0)
	stub := &gatewayStub{f: f, status: "pending", nonce: 4}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	work := t.TempDir()
	platformFile := filepath.Join(work, "platform.json")
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := runAccount(append(args, "--api", srv.URL, "--keystore", dir, "--key", "bob"), &out, strings.NewReader(""))
		return out.String(), err
	}
	if _, err := run("platform", "--out", platformFile); err != nil {
		t.Fatal(err)
	}
	to := addressOn(f.platform, 0, 9)
	if _, err := run("transfer", "--offline", "--to", hex.EncodeToString(to[:]), "--amount", "3"); err == nil {
		t.Fatal("offline signing without --platform")
	}
	if _, err := run("transfer", "--offline", "--platform", platformFile, "--to", hex.EncodeToString(to[:]), "--amount", "3"); err == nil {
		t.Fatal("offline signing without --nonce")
	}
	out, err := run("transfer", "--offline", "--platform", platformFile, "--nonce", "5", "--to", hex.EncodeToString(to[:]), "--amount", "3", "--fee", "1")
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.submitted) != 0 {
		t.Fatal("offline signing sent a transaction")
	}
	signedFile := filepath.Join(work, "signed.json")
	if err = os.WriteFile(signedFile, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = run("submit", "--file", signedFile); err != nil || len(stub.submitted) != 1 {
		t.Fatal(err, len(stub.submitted))
	}
	stub.status = "confirmed"
	if _, err = run("submit", "--file", signedFile); !errors.Is(err, ErrDuplicate) {
		t.Fatal("duplicate not reported:", err)
	}
	// Online signing takes the next nonce from the gateway.
	stub.status = "pending"
	out, err = run("transfer", "--to", hex.EncodeToString(to[:]), "--amount", "3")
	if err != nil {
		t.Fatal(err)
	}
	var res struct{ Submitted Signed }
	if err = json.Unmarshal([]byte(out), &res); err != nil || res.Submitted.Nonce != 5 {
		t.Fatal(out, err)
	}
	// A call to a contract on another shard is refused before signing.
	remote := addressOn(f.platform, 1, 3)
	if _, err = run("call", "--contract", hex.EncodeToString(remote[:]), "--function", "Count", "--gas", "50000"); err == nil || !strings.Contains(err.Error(), "shard 1") {
		t.Fatal("cross-shard call not refused:", err)
	}
}
