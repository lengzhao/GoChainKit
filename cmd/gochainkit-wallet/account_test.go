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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	accountclient "github.com/lengzhao/GoChainKit/client/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	secret "github.com/lengzhao/GoChainKit/keystore/secret"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/tests/wiretest"
	accountwallet "github.com/lengzhao/GoChainKit/wallet/account"
	capartifact "github.com/lengzhao/vm/cap/artifact"
)

// fixture is a count-shard platform: one bound engine per shard and the
// query.Platform a wallet would load from the gateway.
type fixture struct {
	engines  []*account.Engine
	platform *query.Platform
}

func newFixture(t *testing.T, count uint64) *fixture {
	t.Helper()
	pid := bytes.Repeat([]byte{7}, 32)
	f := &fixture{platform: &query.Platform{Platform: hex.EncodeToString(pid), ShardCount: count}}
	for s := range count {
		network := account.ShardNetwork(pid, s+1)
		e, err := account.New(account.Config{Network: network, Signatures: gcked.Verifier{}, Shard: &account.ShardConfig{Platform: pid, ID: s + 1}})
		if err != nil {
			t.Fatal(err)
		}
		chain := core.ID("chain/" + network)
		if err = e.BindChain(chain); err != nil {
			t.Fatal(err)
		}
		f.engines = append(f.engines, e)
		f.platform.Shards = append(f.platform.Shards, query.PlatformShard{ID: s + 1, Network: network, Chain: hex.EncodeToString([]byte(chain))})
	}
	if err := f.platform.Validate(); err != nil {
		t.Fatal(err)
	}
	return f
}

// keystoreWith creates an encrypted keystore holding one fresh key and
// returns the directory and the seed.
func keystoreWith(t *testing.T, id string) (string, []byte) {
	t.Helper()
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "wallet-test-password")
	dir := filepath.Join(t.TempDir(), "keys")
	store, err := keystore.NewEncryptedFile(keystore.FileConfig{Directory: dir}, secret.Default())
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Create(context.Background(), keycap.ID(id), key); err != nil {
		t.Fatal(err)
	}
	return dir, bytes.Clone(key[:32])
}

func openTestWallet(t *testing.T, dir, id string) *accountwallet.Wallet {
	t.Helper()
	store, err := keystore.NewEncryptedFile(keystore.FileConfig{Directory: dir}, secret.Default())
	if err != nil {
		t.Fatal(err)
	}
	w, err := openAccountWallet(context.Background(), store, id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func decodeSigned(t *testing.T, s query.Signed) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(s.Data)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// reencode changes one field of a signed transaction without re-signing.
// TestOneKeySignsEveryChainExplicitly: the same key signs for any chain the
// user names; only that chain accepts the transaction, and changing either
// shard number, dropping Shard or signing under another chain's ID fails.
func TestOneKeySignsEveryChainExplicitly(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, 3)
	dir, seed := keystoreWith(t, "alice")
	w := openTestWallet(t, dir, "alice")
	var other assetcap.Address
	other[0] = 0xa1
	for s := range uint64(3) {
		signed, err := w.Sign(ctx, f.platform, s+1, w.Transfer(other, assetcap.Units(10), assetcap.Units(1), 1, nil))
		if err != nil {
			t.Fatal(err)
		}
		data := decodeSigned(t, signed)
		if signed.Shard != s+1 || signed.Kind != "transfer" || bytes.Contains(data, seed) {
			t.Fatalf("%+v", signed)
		}
		tx, err := f.engines[s].DecodeTransaction(data)
		if err != nil {
			t.Fatalf("chain %d rejects its own transaction: %v", s, err)
		}
		if hex.EncodeToString([]byte(tx.ID())) != signed.ID {
			t.Fatal("ID differs from the node's")
		}
		for k := range uint64(3) {
			if k == s {
				continue
			}
			var wrong *account.WrongShardError
			if _, err = f.engines[k].DecodeTransaction(data); !errors.As(err, &wrong) || wrong.Expected != s+1 {
				t.Fatalf("chain %d accepted or misreported chain %d's transaction: %v", k, s, err)
			}
			// Re-targeting Shard without re-signing fails everywhere.
			forged := wiretest.Edit(t, data, k+1, "Shard")
			for e := range f.engines {
				if _, err = f.engines[e].DecodeTransaction(forged); err == nil {
					t.Fatalf("chain %d accepted Shard %d→%d", e, s, k)
				}
			}
		}
		if _, err = f.engines[s].DecodeTransaction(wiretest.Edit(t, data, nil, "Shard")); err == nil {
			t.Fatal("transaction without Shard accepted")
		}
	}

	// Cross-shard to oneself: DstShard is signed; changing it fails.
	dst := uint64(3)
	if _, err := w.Sign(ctx, f.platform, 2, w.Transfer(w.Addr, assetcap.Units(5), assetcap.Units(1), 2, &dst)); err == nil {
		t.Fatal("signed sibling transfer")
	}
	xs, err := w.Sign(ctx, f.platform, 1, w.Transfer(w.Addr, assetcap.Units(5), assetcap.Units(1), 2, &dst))
	if err != nil {
		t.Fatal(err)
	}
	if xs.Kind != "call" || xs.Operation != "xtransfer" || len(xs.MessageID) != 64 || xs.DstShard == nil || *xs.DstShard != 3 {
		t.Fatalf("%+v", xs)
	}
	data := decodeSigned(t, xs)
	if _, err = f.engines[0].DecodeTransaction(data); err != nil {
		t.Fatal("cross-shard transfer to self rejected:", err)
	}
	for _, d := range []any{1, nil} {
		if _, err = f.engines[0].DecodeTransaction(wiretest.Edit(t, data, d, "Args", "DstShard")); err == nil {
			t.Fatalf("DstShard changed to %v accepted", d)
		}
	}

	// A signature under another chain's ID (stale or swapped platform file).
	swapped := *f.platform
	swapped.Shards = append([]query.PlatformShard(nil), f.platform.Shards...)
	swapped.Shards[1].Chain = f.platform.Shards[0].Chain
	bad, err := w.Sign(ctx, &swapped, 2, w.Transfer(other, assetcap.Units(10), assetcap.Units(1), 1, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.engines[1].DecodeTransaction(decodeSigned(t, bad)); err == nil || errors.As(err, new(*account.WrongShardError)) {
		t.Fatal("signature under chain 1's ID accepted on chain 2:", err)
	}
	if _, err = w.Sign(ctx, f.platform, 4, w.Transfer(other, assetcap.Units(1), assetcap.Units(0), 1, nil)); err == nil {
		t.Fatal("signed for a shard outside the platform")
	}
}

// fakePackage is a structurally valid contract package: Address only reads
// the manifest digest.
func fakePackage(t *testing.T) []byte {
	t.Helper()
	meta, _ := wirecodec.Marshal(capartifact.Artifact{ManifestSHA256: strings.Repeat("ab", 32)})
	pkg := []byte("contract-artifact-v1\x00")
	pkg = binary.BigEndian.AppendUint32(pkg, uint32(len(meta)))
	pkg = append(pkg, meta...)
	return append(pkg, []byte("\x00asm wasm bytes")...)
}

// TestDeployOnEachChain: one package has one code address on every chain,
// equal to the node's derivation and independent of the deploying key.
func TestDeployOnEachChain(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, 2)
	dir, _ := keystoreWith(t, "dev")
	w := openTestWallet(t, dir, "dev")
	pkg := fakePackage(t)
	id, err := artifact.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := account.ContractAddress(id)
	for s := range uint64(2) {
		for nonce := uint64(1); nonce <= 2; nonce++ {
			tx, addr, err := w.Deploy(f.platform, s+1, pkg, 1_000_000, assetcap.Units(1_000_000), nonce)
			if err != nil {
				t.Fatal(err)
			}
			if addr != want {
				t.Fatalf("chain %d nonce %d: address %x, want the code address %x", s+1, nonce, addr, want)
			}
			signed, err := w.Sign(ctx, f.platform, s+1, tx)
			if err != nil || signed.Shard != s+1 || signed.Kind != "deploy" {
				t.Fatal(signed, err)
			}
		}
	}
	call, err := w.Call(assetcap.Address{9}, "Incr", []any{int64(5)}, 50_000, assetcap.Units(50_000), 2)
	if err != nil {
		t.Fatal(err)
	}
	if signed, err := w.Sign(ctx, f.platform, 2, call); err != nil || signed.Kind != "call" || signed.Shard != 2 {
		t.Fatal(signed, err)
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
	f            *fixture
	submitted    [][]byte
	status       string
	nonce        uint64
	accountReads []uint64
	hits         int
	credits      map[uint64]uint64 // cross-shard amounts credited per chain
	// creditMode shapes the destination after a cross-shard submission:
	// "" credits the transfer; "none" leaves it in flight; "unrelated"
	// leaves it in flight while another transfer credits the same amount;
	// "spent" credits it and the recipient spends it in the same block.
	creditMode string
	confirmed  map[string]bool // submitted IDs reported confirmed
	// transfers, when set, serves GET /v1/transfers (an S6 gateway): one
	// view per request, the last repeating. Unset, the route is absent and
	// answers the mux's plain 404 like a pre-S6 gateway.
	transfers []gateway.TransferStatus
	reads     int
	foreign   bool // answer with the views' own origin/tx (another transfer)
}

func (g *gatewayStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.hits++
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v1/shards":
		var shards []map[string]any
		for _, s := range g.f.platform.Shards {
			shards = append(shards, map[string]any{"id": s.ID, "network": s.Network, "chain": s.Chain, "reachable": true})
		}
		json.NewEncoder(w).Encode(map[string]any{"platform": g.f.platform.Platform, "shardCount": g.f.platform.ShardCount, "shards": shards})
	case strings.HasPrefix(r.URL.Path, "/v1/shards/") && strings.Contains(r.URL.Path, "/accounts/"):
		var s uint64
		var addr string
		fmt.Sscanf(r.URL.Path, "/v1/shards/%d/accounts/%s", &s, &addr)
		w.Header().Set("X-Shard", strconv.FormatUint(s, 10))
		g.accountReads = append(g.accountReads, s)
		json.NewEncoder(w).Encode(map[string]any{"address": addr, "balance": jsonUint(100 + uint64(s-1) + g.credits[s]), "nonce": jsonUint(g.nonce)})
	case r.URL.Path == "/v1/fees":
		var s uint64
		fmt.Sscanf(r.URL.Query().Get("shard"), "%d", &s)
		json.NewEncoder(w).Encode(map[string]any{"shard": s, "from": 0, "fees": g.f.platform.Shards[s-1].Fees})
	case strings.HasPrefix(r.URL.Path, "/v1/transfers/"):
		if g.transfers == nil {
			w.Header().Del("Content-Type")
			http.NotFound(w, r)
			return
		}
		v := g.transfers[min(g.reads, len(g.transfers)-1)]
		g.reads++
		if !g.foreign { // answer for the requested transfer
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/transfers/"), "/")
			o, _ := strconv.ParseUint(parts[0], 10, 32)
			v.Origin, v.Tx = uint64(o), parts[1]
		}
		json.NewEncoder(w).Encode(v)
	case strings.HasPrefix(r.URL.Path, "/v1/transactions/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/transactions/")
		if !g.confirmed[id] {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"code":"not_found"}}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "confirmed", "blockId": "bb", "index": "0"})
	case strings.Contains(r.URL.Path, "/receipts/"):
		w.Header().Set("X-Shard", strings.Split(r.URL.Path, "/")[3])
		receipt, _ := wirecodec.Marshal(account.Receipt{Status: account.StatusSuccess})
		json.NewEncoder(w).Encode(map[string]any{"id": r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], "data": receipt, "blockId": "bb", "index": "0"})
	case r.URL.Path == "/v1/transactions" && r.Method == "POST":
		var in struct{ Data string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		data, _ := base64.StdEncoding.DecodeString(in.Data)
		var tx account.Transaction
		_ = wirecodec.Unmarshal(data, &tx)
		if tx.Shard == nil || *tx.Shard == 0 || *tx.Shard > uint64(len(g.f.engines)) {
			w.WriteHeader(422)
			io.WriteString(w, `{"error":{"code":"invalid_transaction"}}`)
			return
		}
		wrapped, err := g.f.engines[*tx.Shard-1].DecodeTransaction(data)
		if err != nil {
			w.WriteHeader(422)
			io.WriteString(w, `{"error":{"code":"invalid_transaction"}}`)
			return
		}
		g.submitted = append(g.submitted, data)
		if g.confirmed == nil {
			g.confirmed = map[string]bool{}
		}
		g.confirmed[hex.EncodeToString([]byte(wrapped.ID()))] = true
		if tx.Destination() != nil {
			if g.credits == nil {
				g.credits = map[uint64]uint64{}
			}
			switch g.creditMode {
			case "", "unrelated": // this transfer, or another of the same amount
				call, _ := tx.Native()
				v, _ := call.Amount().Uint64()
				g.credits[*tx.Destination()] += v
			case "none", "spent": // in flight; or credited and spent at once
			}
		}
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

// TestCLIExplicitChains drives the CLI: no command picks a chain for the
// user, balance reads one or every chain, offline signing sends nothing, a
// resubmitted confirmed transaction is a duplicate.
func TestCLIExplicitChains(t *testing.T) {
	f := newFixture(t, 2)
	dir, _ := keystoreWith(t, "bob")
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
	to := hex.EncodeToString(bytes.Repeat([]byte{9}, 32))
	transfer := func(flags ...string) (string, error) {
		return run(append([]string{"transfer", "--offline", "--platform", platformFile, "--shard", "1", "--nonce", "5", "--to", to}, flags...)...)
	}
	for input, want := range map[string]string{"0.1": "100000000000000000", "1.2500": "1250000000000000000", "0.000000000000000001": "1", "1.123456789012345678": "1123456789012345678", "10000": "10000000000000000000000"} {
		out, err := transfer("--amount-gck", input)
		var v struct {
			query.Signed
			AmountGCK, FeeGCK, TotalGCK string
		}
		if err != nil || json.Unmarshal([]byte(out), &v) != nil {
			t.Fatal(input, out, err)
		}
		tx, err := accountwallet.DecodeSigned(v.Signed)
		if err != nil {
			t.Fatal(err)
		}
		a, err := tx.TransferAmount()
		total, addErr := a.Add(tx.MaxFee)
		if err != nil || addErr != nil || a.String() != want || v.AmountGCK != a.Coins() || v.FeeGCK != tx.MaxFee.Coins() || v.TotalGCK != total.Coins() {
			t.Fatal(input, out, err)
		}
	}
	for _, input := range []string{"0", "-1", "1e3", "1.0000000000000000000", "340282366920938463463.374607431768211456"} {
		if _, err := transfer("--amount-gck", input); err == nil {
			t.Fatal(input)
		}
	}
	if _, err := transfer("--amount", "1", "--amount-gck", "1"); err == nil {
		t.Fatal("mixed units")
	}
	for _, args := range [][]string{
		{"balance"},
		{"transfer", "--to", to, "--amount", "3"},
		{"deploy", "--package", "x", "--gas", "1"},
		{"call", "--contract", to, "--function", "F", "--gas", "1"},
	} {
		if _, err := run(args...); err == nil || !strings.Contains(err.Error(), "--shard required") {
			t.Fatalf("%v without --shard: %v", args, err)
		}
	}
	if _, err := run("transfer", "--shard", "2", "--dst-shard", "2", "--to", to, "--amount", "3"); err == nil {
		t.Fatal("--dst-shard equal to --shard accepted")
	}
	if _, err := run("transfer", "--shard", "3", "--to", to, "--amount", "3"); err == nil {
		t.Fatal("shard outside the platform accepted")
	}
	out, err := run("balance", "--all")
	if err != nil {
		t.Fatal(err)
	}
	var rows []gateway.AccountState
	if err = json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 2 || rows[1].Shard != 2 || rows[1].Balance != assetcap.Units(101) {
		t.Fatal(out, err)
	}
	if out, err = run("balance", "--shard", "1"); err != nil || !strings.Contains(out, `"balance": "100"`) {
		t.Fatal(out, err)
	}
	if _, err = run("transfer", "--offline", "--platform", platformFile, "--shard", "2", "--to", to, "--amount", "3"); err == nil {
		t.Fatal("offline signing without --nonce")
	}
	reads := len(stub.accountReads)
	out, err = run("transfer", "--offline", "--platform", platformFile, "--shard", "2", "--dst-shard", "1", "--nonce", "5", "--to", to, "--amount", "3", "--fee", "1")
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.submitted) != 0 || len(stub.accountReads) != reads {
		t.Fatal("offline signing used the network")
	}
	var signed query.Signed
	if err = json.Unmarshal([]byte(out), &signed); err != nil || signed.Shard != 2 || signed.DstShard == nil || *signed.DstShard != 1 || signed.Kind != "call" || signed.Operation != "xtransfer" {
		t.Fatal(out, err)
	}
	signedFile := filepath.Join(work, "signed.json")
	if err = os.WriteFile(signedFile, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = run("submit", "--file", signedFile); err != nil || len(stub.submitted) != 1 {
		t.Fatal(err, len(stub.submitted))
	}
	stub.status = "confirmed"
	if _, err = run("submit", "--file", signedFile); !errors.Is(err, gateway.ErrDuplicate) {
		t.Fatal("duplicate not reported:", err)
	}
	// Online signing takes the next nonce of the named chain.
	stub.status = "pending"
	out, err = run("transfer", "--shard", "1", "--to", to, "--amount", "3")
	if err != nil {
		t.Fatal(err)
	}
	var res struct{ Submitted query.Signed }
	if err = json.Unmarshal([]byte(out), &res); err != nil || res.Submitted.Nonce != 5 || res.Submitted.Shard != 1 || stub.accountReads[len(stub.accountReads)-2] != 1 {
		t.Fatal(out, err)
	}
}

// TestChainFlagsByPresence: --dst-shard counts when given, not by value.
// Omitted means a plain transfer, an explicit 0 is chain 1, and explicit
// negative --shard / --dst-shard values, or a destination on a contract
// transaction, fail before any request, signature or broadcast.
func TestChainFlagsByPresence(t *testing.T) {
	f := newFixture(t, 2)
	dir, _ := keystoreWith(t, "carol")
	stub := &gatewayStub{f: f, status: "pending", nonce: 0}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	platformFile := filepath.Join(t.TempDir(), "platform.json")
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := runAccount(append(args, "--api", srv.URL, "--keystore", dir, "--key", "carol"), &out, strings.NewReader(""))
		return out.String(), err
	}
	if _, err := run("platform", "--out", platformFile); err != nil {
		t.Fatal(err)
	}
	to := hex.EncodeToString(bytes.Repeat([]byte{4}, 32))
	sign := func(extra ...string) (query.Signed, error) {
		out, err := run(append([]string{"transfer", "--offline", "--platform", platformFile, "--nonce", "1", "--to", to, "--amount", "2"}, extra...)...)
		var s query.Signed
		if err == nil {
			err = json.Unmarshal([]byte(out), &s)
		}
		return s, err
	}
	// Omitted: plain transfer on the named chain, no destination signed.
	s, err := sign("--shard", "2")
	if err != nil || s.Kind != "transfer" || s.DstShard != nil || s.Shard != 2 {
		t.Fatalf("omitted --dst-shard: %+v %v", s, err)
	}
	if _, ok := mustTx(t, s)["DstShard"]; ok {
		t.Fatal("DstShard signed without --dst-shard")
	}
	// Explicit 1 is chain 1, for both flags.
	s, err = sign("--shard", "2", "--dst-shard", "1")
	if err != nil || s.Kind != "call" || s.Operation != "xtransfer" || s.DstShard == nil || *s.DstShard != 1 {
		t.Fatalf("--dst-shard 1: %+v %v", s, err)
	}
	if tx, err := accountwallet.DecodeSigned(s); err != nil || !tx.CrossTransfer() || *tx.Destination() != 1 {
		t.Fatal("destination not signed", err)
	}
	if s, err = sign("--shard", "1"); err != nil || s.Shard != 1 || s.Kind != "transfer" {
		t.Fatalf("--shard 1: %+v %v", s, err)
	}
	if _, err = sign("--shard", "1", "--dst-shard", "1"); err == nil {
		t.Fatal("--dst-shard equal to --shard 1 accepted")
	}

	// Rejected before any request, signature or broadcast (online mode, so
	// a silent fallback would fetch the nonce and submit).
	hits := stub.hits
	for _, args := range [][]string{
		{"transfer", "--shard", "1", "--dst-shard", "-1", "--to", to, "--amount", "2"},
		{"transfer", "--shard", "1", "--dst-shard", "-2", "--to", to, "--amount", "2"},
		{"transfer", "--shard", "-1", "--to", to, "--amount", "2"},
		{"transfer", "--shard", "-2", "--dst-shard", "2", "--to", to, "--amount", "2"},
		{"balance", "--shard", "-1"},
		{"balance", "--shard", "0"},
		{"transfer", "--shard", "1", "--dst-shard", "0", "--to", to, "--amount", "2"},
		{"receipt", "--shard", "-1", "--id", strings.Repeat("ab", 32)},
		{"deploy", "--shard", "1", "--dst-shard", "2", "--package", "x", "--gas", "1"},
		{"deploy", "--shard", "1", "--dst-shard", "1", "--package", "x", "--gas", "1"},
		{"call", "--shard", "1", "--dst-shard", "2", "--contract", to, "--function", "F", "--gas", "1"},
		{"call", "--shard", "2", "--dst-shard", "1", "--contract", to, "--function", "F", "--gas", "1"},
	} {
		out, err := run(args...)
		if err == nil || out != "" {
			t.Fatalf("%v: accepted (%q)", args, out)
		}
		if !strings.Contains(err.Error(), "invalid value") && !strings.Contains(err.Error(), "positive") && !strings.Contains(err.Error(), "transfers, registrations and delegations only") {
			t.Fatalf("%v: unexpected error %v", args, err)
		}
	}
	if stub.hits != hits || len(stub.submitted) != 0 {
		t.Fatalf("rejected commands reached the gateway: %d requests, %d submissions", stub.hits-hits, len(stub.submitted))
	}
	// Offline negative values sign nothing either.
	if _, err = sign("--shard", "2", "--dst-shard", "-1"); err == nil {
		t.Fatal("offline --dst-shard -1 signed")
	}
}

func mustTx(t *testing.T, s query.Signed) map[string]any {
	t.Helper()
	var tx map[string]any
	decoded, err := accountwallet.DecodeSigned(s)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &tx); err != nil {
		t.Fatal(err)
	}
	return tx
}

// TestFeesQuotedByExecutingChain: two chains with different fee tables.
// Without --fee the wallet pays the executing chain's minimum (cross-shard
// minimum for xtransfer, gas × that chain's gas price for contracts); an
// explicit fee below it is refused before any request; explicit shard 0 is
// priced as chain 1. A cross-shard transfer reports the full amount arriving.
func TestFeesQuotedByExecutingChain(t *testing.T) {
	f := newFixture(t, 2)
	f.platform.Shards[0].Fees = assetcap.FeeRule{GasPrice: assetcap.Units(1)}
	f.platform.Shards[1].Fees = assetcap.FeeRule{GasPrice: assetcap.Units(2)}
	dir, _ := keystoreWith(t, "dora")
	stub := &gatewayStub{f: f, status: "pending"}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	platformFile := filepath.Join(t.TempDir(), "platform.json")
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := runAccount(append(args, "--api", srv.URL, "--keystore", dir, "--key", "dora"), &out, strings.NewReader(""))
		return out.String(), err
	}
	out, err := run("platform", "--out", platformFile)
	if err != nil || !strings.Contains(out, `"gasPrice": "2"`) {
		t.Fatal(out, err)
	}
	if out, err = run("fees", "--shard", "1"); err != nil || !strings.Contains(out, `"gasPrice": "1"`) {
		t.Fatal(out, err)
	}
	if _, err = run("fees"); err == nil {
		t.Fatal("fees without --shard")
	}
	to := hex.EncodeToString(bytes.Repeat([]byte{5}, 32))
	sign := func(extra ...string) (query.Signed, error) {
		out, err := run(append(extra, "--offline", "--platform", platformFile, "--nonce", "1")...)
		var s query.Signed
		if err == nil {
			err = json.Unmarshal([]byte(out), &s)
		}
		return s, err
	}
	for _, c := range []struct {
		args []string
		fee  uint64
	}{
		{[]string{"transfer", "--shard", "1", "--to", to, "--amount", "9"}, 1},
		{[]string{"transfer", "--shard", "2", "--to", to, "--amount", "9"}, 2},
		{[]string{"transfer", "--shard", "1", "--dst-shard", "2", "--to", to, "--amount", "9"}, 1},
		{[]string{"transfer", "--shard", "2", "--dst-shard", "1", "--to", to, "--amount", "9"}, 2},
		{[]string{"call", "--shard", "1", "--contract", to, "--function", "F", "--gas", "1000"}, 1000},
		{[]string{"call", "--shard", "2", "--contract", to, "--function", "F", "--gas", "1000"}, 2000},
		{[]string{"transfer", "--shard", "2", "--to", to, "--amount", "9", "--fee", "7"}, 7},
	} {
		s, err := sign(c.args...)
		if err != nil || s.Fee != assetcap.Units(c.fee) || mustTx(t, s)["MaxFee"] != fmt.Sprint(c.fee) {
			t.Fatalf("%v: fee %d (want %d) %v", c.args, s.Fee, c.fee, err)
		}
	}
	hits := stub.hits
	for _, args := range [][]string{
		{"transfer", "--shard", "2", "--dst-shard", "1", "--to", to, "--amount", "9", "--fee", "1"},
		{"transfer", "--shard", "1", "--to", to, "--amount", "9", "--fee", "0"},
		{"call", "--shard", "2", "--contract", to, "--function", "F", "--gas", "1000", "--fee", "1999"},
	} {
		if out, err := run(append(args, "--offline", "--platform", platformFile, "--nonce", "1")...); err == nil || out != "" || !strings.Contains(err.Error(), "below chain") {
			t.Fatalf("%v: %q %v", args, out, err)
		}
		if out, err := run(args...); err == nil || out != "" {
			t.Fatalf("%v online: %q %v", args, out, err)
		}
	}
	// Online rejections stop after the nonce read: nothing is signed or sent.
	if len(stub.submitted) != 0 {
		t.Fatalf("underpriced transactions submitted (%d requests)", stub.hits-hits)
	}

	// Same address both ways: only the source charges; the destination
	// balance change is reported, unverified, never as this transfer's arrival.
	me, err := run("address")
	if err != nil {
		t.Fatal(err)
	}
	var who struct{ Address string }
	_ = json.Unmarshal([]byte(me), &who)
	for _, dir := range [][2]string{{"1", "2"}, {"2", "1"}} {
		out, err = run("transfer", "--shard", dir[0], "--dst-shard", dir[1], "--to", who.Address, "--amount", "40", "--wait", "--timeout", "30s")
		if err != nil {
			t.Fatal(err)
		}
		var res struct {
			Submitted   query.Signed
			Destination gateway.DestinationObservation
		}
		if err = json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatal(out, err)
		}
		src, d := res.Submitted.Shard, res.Destination
		want := map[uint64]uint64{1: 1, 2: 2}[src]
		if d.Observation != gateway.BalanceIncreaseObserved || d.Verified || d.Amount != assetcap.Units(40) || d.Increase != "40" || res.Submitted.Fee != assetcap.Units(want) || fmt.Sprint(d.Shard) != dir[1] || d.To != who.Address {
			t.Fatalf("%v: %s", dir, out)
		}
		if strings.Contains(out, "credited") {
			t.Fatalf("%v: claims arrival before S6: %s", dir, out)
		}
	}
}

// TestDestinationObservationNeverClaimsArrival: before S6 a balance change
// is reported as an unverified observation. An unrelated same-amount credit
// while this transfer is in flight, a credit spent in the same block, and an
// observation window that ends with nothing visible are all reported
// faithfully, and none of them is "credited" or verified.
func TestDestinationObservationNeverClaimsArrival(t *testing.T) {
	old := trackInterval
	trackInterval = 10 * time.Millisecond
	defer func() { trackInterval = old }()
	f := newFixture(t, 2)
	dir, _ := keystoreWith(t, "erin")
	to := hex.EncodeToString(bytes.Repeat([]byte{6}, 32))
	for _, c := range []struct {
		mode, observation, increase string
	}{
		{"unrelated", gateway.BalanceIncreaseObserved, "25"},
		{"spent", gateway.NoIncreaseObserved, "0"},
		{"none", gateway.NoIncreaseObserved, "0"},
	} {
		stub := &gatewayStub{f: f, status: "pending", creditMode: c.mode}
		srv := httptest.NewServer(stub)
		var out bytes.Buffer
		start := time.Now()
		err := runAccount([]string{"transfer", "--shard", "1", "--dst-shard", "2", "--to", to, "--amount", "25", "--wait", "--observe-timeout", "300ms", "--api", srv.URL, "--keystore", dir, "--key", "erin"}, &out, strings.NewReader(""))
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", c.mode, err)
		}
		var res struct{ Destination map[string]any }
		if err = json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatal(out.String(), err)
		}
		d := res.Destination
		if d["observation"] != c.observation || d["increase"] != c.increase || d["verified"] != false || !strings.Contains(fmt.Sprint(d["note"]), "S6") {
			t.Fatalf("%s: %s", c.mode, out.String())
		}
		if strings.Contains(out.String(), "credited") {
			t.Fatalf("%s: claims arrival: %s", c.mode, out.String())
		}
		if c.observation == gateway.NoIncreaseObserved && time.Since(start) < 300*time.Millisecond {
			t.Fatalf("%s: stopped observing before the window ended", c.mode)
		}
	}
	// A balance that fell is reported as a negative change.
	o := gateway.NewObservation(1, assetcap.Address{1}, assetcap.Units(10), assetcap.Units(100))
	o.Sample(assetcap.Units(90))
	if o.Increase != "-10" || o.Observation != gateway.NoIncreaseObserved || o.Verified {
		t.Fatalf("%+v", o)
	}
}

// TestQuoteRejectsUnknownShard: a shard outside the platform is an error,
// never an index panic.
func TestQuoteRejectsUnknownShard(t *testing.T) {
	f := newFixture(t, 2)
	for _, s := range []uint64{0, 3, 1 << 32, ^uint64(0)} {
		if _, err := accountwallet.Quote(f.platform, s, account.Transaction{Call: account.Call{}}); err == nil {
			t.Fatalf("shard %d quoted", s)
		}
	}
	if q, err := accountwallet.Quote(f.platform, 1, account.Transaction{Call: account.Call{GasLimit: ^uint64(0)}}); err != nil || q != assetcap.Units(^uint64(0)) {
		t.Fatal(q, err)
	}
	// 128-bit fees: a 64-bit gas limit overflows only with a price of 2^65 or more.
	f.platform.Shards[0].Fees.GasPrice = assetcap.AmountFromParts(2, 0)
	if _, err := accountwallet.Quote(f.platform, 1, account.Transaction{Call: account.Call{GasLimit: ^uint64(0)}}); err == nil {
		t.Fatal("gas × price overflow quoted")
	}
}

// Vault commands sign the payload the chain expects and pay the executing
// chain's transfer minimum, or its cross-shard minimum for a neighbor vote.
func TestStakeCommands(t *testing.T) {
	f := newFixture(t, 2)
	f.platform.Shards[0].Fees = assetcap.FeeRule{GasPrice: assetcap.Units(1)}
	f.platform.Shards[1].Fees = assetcap.FeeRule{GasPrice: assetcap.Units(2)}
	dir, _ := keystoreWith(t, "dora")
	stub := &gatewayStub{f: f, status: "pending"}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	platformFile := filepath.Join(t.TempDir(), "platform.json")
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := runAccount(append(args, "--api", srv.URL, "--keystore", dir, "--key", "dora"), &out, strings.NewReader(""))
		return out.String(), err
	}
	if _, err := run("platform", "--out", platformFile); err != nil {
		t.Fatal(err)
	}
	cand := hex.EncodeToString(bytes.Repeat([]byte{5}, 32))
	memberDir, seed := keystoreWith(t, "consensus")
	// Shard 1 with elections, bound to the same chain, decodes registrations.
	pid := bytes.Repeat([]byte{7}, 32)
	elect, err := account.New(account.Config{Network: f.platform.Shards[0].Network, Signatures: gcked.Verifier{},
		Shard: &account.ShardConfig{Platform: pid, ID: 1, Election: &system.ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: assetcap.Units(100)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = elect.BindChain(f.platform.ChainID(1)); err != nil {
		t.Fatal(err)
	}
	signer := hex.EncodeToString(ed25519.NewKeyFromSeed(seed)[32:])
	args := func(m map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(m)
		var call account.Transaction
		if json.Unmarshal(raw, &call) != nil || call.Contract != system.Election.Address() || call.GasLimit == 0 {
			t.Fatal("wrong election call")
		}
		inv, ok := call.Native()
		if !ok {
			t.Fatal("missing native method")
		}
		b, err := json.Marshal(inv.Args)
		if err != nil {
			t.Fatal(err)
		}
		var args map[string]any
		if err = json.Unmarshal(b, &args); err != nil {
			t.Fatal(err)
		}
		return args
	}
	proved := func(m map[string]any) bool {
		data, _ := json.Marshal(m)
		var tx account.Transaction
		if json.Unmarshal(data, &tx) != nil {
			return false
		}
		call, ok := tx.Native()
		if !ok {
			return false
		}
		candidate := call.Args.(*system.CandidatePayload).Candidate
		if candidate == nil || hex.EncodeToString(candidate.Member.Key.Bytes) != signer {
			return false
		}
		payload, err := call.CandidatePayload()
		if err != nil || (gcked.Verifier{}).Verify(context.Background(), candidate.Member.Key, system.CandidateDomain(f.platform.ChainID(1)), payload, candidate.Proof) != nil {
			return false
		}
		// The executing chain's own decoder checks both signatures.
		canonical, _ := wirecodec.Marshal(tx)
		_, err = elect.DecodeTransaction(canonical)
		return err == nil
	}
	for _, c := range []struct {
		args  []string
		kind  string
		fee   uint64
		check func(map[string]any) bool
	}{
		{[]string{"candidate", "--shard", "1", "--member-id", "node-x", "--member-keystore", memberDir, "--amount", "100"}, "candidate", 4,
			func(m map[string]any) bool { return proved(m) && args(m)["Stake"] == "100" }},
		{[]string{"candidate", "--shard", "1", "--member-id", "node-x", "--member-keystore", memberDir, "--signer-key", strings.ToUpper(signer), "--amount", "100"}, "candidate", 4, proved},
		{[]string{"candidate", "--shard", "1", "--dst-shard", "2", "--member-id", "node-x", "--member-keystore", memberDir, "--amount", "100"}, "candidate", 4,
			func(m map[string]any) bool { return proved(m) && args(m)["ToShard"] == float64(2) }},
		{[]string{"delegate", "--shard", "2", "--candidate", cand, "--amount", "7"}, "delegate", 4,
			func(m map[string]any) bool {
				return args(m)["ToShard"] == nil && args(m)["Amount"] == "7"
			}},
		{[]string{"delegate", "--shard", "2", "--dst-shard", "1", "--candidate", cand, "--amount", "7"}, "delegate", 4,
			func(m map[string]any) bool { return args(m)["ToShard"] == float64(1) }},
		{[]string{"unbond", "--shard", "1", "--candidate", cand, "--shares", "70000"}, "unbond", 2,
			func(m map[string]any) bool { return args(m)["Shares"] == "70000" }},
		{[]string{"redeem", "--shard", "1", "--candidate", cand, "--ticket", "3"}, "redeem", 2,
			func(m map[string]any) bool { return args(m)["TicketID"] == float64(3) }},
		{[]string{"resign", "--shard", "1"}, "resign", 2, func(map[string]any) bool { return true }},
	} {
		out, err := run(append(c.args, "--offline", "--platform", platformFile, "--nonce", "1")...)
		var s query.Signed
		if err == nil {
			err = json.Unmarshal([]byte(out), &s)
		}
		if err != nil || s.Kind != "call" || s.Operation != c.kind || s.Fee != assetcap.Units(c.fee) || !c.check(mustTx(t, s)) {
			t.Fatalf("%v: %+v %v", c.args, s, err)
		}
	}
	for _, args := range [][]string{
		{"candidate", "--shard", "1", "--member-id", "x", "--member-keystore", memberDir, "--signer-key", "zz", "--amount", "1"},
		{"candidate", "--shard", "1", "--member-id", "x", "--signer-key", signer, "--amount", "1"},
		{"candidate", "--shard", "1", "--member-id", "x", "--member-keystore", memberDir, "--member-key", "dora", "--amount", "1"},
		{"candidate", "--shard", "1", "--member-id", "x", "--member-keystore", memberDir, "--member-password-env", "GCK_UNSET_PASSWORD", "--amount", "1"},
		{"unbond", "--shard", "1", "--candidate", cand, "--shares", "0"},
		{"redeem", "--shard", "1", "--candidate", cand},
		{"delegate", "--shard", "1", "--amount", "1"},
	} {
		if _, err := run(append(args, "--offline", "--platform", platformFile, "--nonce", "1")...); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
}

func TestWaitForElectionMessage(t *testing.T) {
	id := strings.Repeat("ab", 32)
	for method, p := range map[string]account.Call{
		"Delegate": system.Election.MustCall("Delegate", system.DelegatePayload{Candidate: assetcap.Address{8}, ToShard: account.ShardID(2), Amount: assetcap.Units(90)}),
		"Register": system.Election.MustCall("Register", system.CandidatePayload{ToShard: account.ShardID(2), Stake: assetcap.Units(90)}),
	} {
		tx := account.Transaction{Shard: account.ShardID(1), PublicKey: bytes.Repeat([]byte{1}, 32), Call: p}
		call, ok := tx.Native()
		if !ok {
			t.Fatalf("expected %s", method)
		}
		for _, status := range []string{system.StakeMinted, system.StakeCredited} {
			t.Run(method+"/"+status, func(t *testing.T) {
				result := system.StakeResult{Origin: 1, Voter: call.Sender(), Candidate: call.Target(), Amount: call.Amount(), Status: status}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/shards/2/messages/"+id {
						http.NotFound(w, r)
						return
					}
					raw, _ := wirecodec.Marshal(result)
					json.NewEncoder(w).Encode(map[string]any{"found": true, "output": raw})
				}))
				defer srv.Close()
				g := gateway.Gateway{BaseURL: srv.URL, HTTP: srv.Client()}
				got, err := accountclient.WaitVote(context.Background(), &g, id, call)
				if err != nil || got.Status != status {
					t.Fatalf("got %v: %v", got, err)
				}
			})
		}
	}
}

func TestSaveSubmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "signed.json")
	s := query.Signed{ID: "abc", Data: "AA==", Shard: 1, Nonce: 4}
	if err := saveSubmission(path, s); err != nil {
		t.Fatal(err)
	}
	if err := saveSubmission(path, query.Signed{}); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal(info, err)
	}
	b, err := os.ReadFile(path)
	var got query.Signed
	if err != nil || json.Unmarshal(b, &got) != nil || got.ID != s.ID || got.Data != s.Data || got.Nonce != s.Nonce {
		t.Fatal(got, err)
	}
}
