package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	apihttp "github.com/lengzhao/GoChainKit/api/http"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	modelcap "github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/contract/compiler"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/node/assembly"
	"github.com/lengzhao/pluginkit/build"
)

const counterContract = `package contract

import "github.com/lengzhao/vm/contractapi"

func Incr(n int64) (int64, error) {
	v, _, err := contractapi.GetAs[int64](contractapi.DefaultObject(), "count")
	if err != nil {
		return 0, err
	}
	v += n
	if err := contractapi.SetAs(contractapi.DefaultObject(), "count", v); err != nil {
		return 0, err
	}
	contractapi.Log("incr", "by", n)
	return v, nil
}
`

// TestContractNodeDeployCallAndRestart runs the pow-account preset with
// contracts enabled: deploy and call through the HTTP API, then restart the
// node with an empty contract cache and keep calling the committed contract.
func TestContractNodeDeployCallAndRestart(t *testing.T) {
	if raceEnabled {
		// Compression, Wasm compilation and package hashing take minutes
		// under -race. The contract and model/account suites cover the same
		// logic under -race; CI runs this node test without it.
		t.Skip("contract node test runs without -race")
	}
	work := t.TempDir()
	pkg, err := compiler.Compile(context.Background(), counterContract, filepath.Join(work, "build"))
	if err != nil {
		t.Fatal(err)
	}
	code, err := account.CompressCode(pkg)
	if err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, 32))
	sender := asset.AddressOf(key.Public().(ed25519.PublicKey))
	const supply = uint64(1 << 40)
	const network = "composed-account"

	data, err := os.ReadFile("../../presets/pow-account.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := assembly.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	graph := cfg.Plugins
	plugin := func(id string) map[string]any { return graph[id].(map[string]any) }
	t.Setenv("GOCHAINKIT_KEYSTORE_PASSWORD", "integration-only-password")
	plugin("backend")["config"] = map[string]any{"path": filepath.Join(work, "chain.db")}
	plugin("keys")["config"] = map[string]any{"directory": filepath.Join(work, "keys")}
	plugin("network")["config"] = map[string]any{"listen": []string{"/ip4/127.0.0.1/tcp/0"}}
	plugin("consensus")["config"] = map[string]any{"interval": "20ms"}
	plugin("rule")["config"] = map[string]any{"retargetInterval": 2016, "targetSpacing": 10, "initialReward": "50"}
	// Contract-enabled sizing: one deploy (about 1.8 MB encoded) per block,
	// below the 4 MiB network message limit.
	plugin("builder")["config"] = map[string]any{"maxTransactionBytes": 3 << 20}
	plugin("api-query")["config"] = map[string]any{"maxTransactionBytes": account.MaxContractTransactionBytes}
	plugin("api")["config"] = map[string]any{"listen": "127.0.0.1:0", "maxRequestBytes": 5 << 20}
	plugin("model")["config"] = map[string]any{"Allocations": []assetcap.Allocation{{Address: sender, Amount: assetcap.Units(supply)}}}
	plugin("model")["deps"] = map[string]any{"signatures": "verifier", "contracts": "contracts", "journals": "journals"}
	graph["contracts"] = map[string]any{"use": "contract/vm", "config": map[string]any{"cacheDir": filepath.Join(work, "cache-1")}}
	graph["journals"] = map[string]any{"use": "storage/journal"}

	url, result, stop := startAPIGraph(t, graph)
	p, err := build.RequireByID[core.Protocol](result, "protocol", "protocol")
	if err != nil {
		t.Fatal(err)
	}
	submit := func(url string, tx account.Transaction) string {
		t.Helper()
		chain := p.(modelcap.Provider).ExecutionModel().(*account.Engine).Chain()
		if err := tx.Sign(context.Background(), gcked.Key(key), chain); err != nil {
			t.Fatal(err)
		}
		w, err := account.Wrap(tx, chain)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := p.EncodeTransaction(w)
		if err != nil {
			t.Fatal(err)
		}
		id := apihttp.Hex(w.ID())
		apiCall(t, url+"/v1/transactions", "POST", map[string]any{"data": encoded}, 202)
		return id
	}
	receipt := func(url, id string) account.Receipt {
		t.Helper()
		waitConfirmed(t, url, id)
		v := apiCall(t, url+"/v1/receipts/"+id, "GET", nil, 200)
		raw, err := base64.StdEncoding.DecodeString(v["data"].(string))
		if err != nil {
			t.Fatal(err)
		}
		r, err := account.DecodeReceipt(raw)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	incr := func(n int64) []byte {
		in, err := contract.EncodeCall("Incr", n)
		if err != nil {
			t.Fatal(err)
		}
		return in
	}

	address, err := contract.Address(pkg)
	if err != nil {
		t.Fatal(err)
	}
	to, err := account.ContractAddress(address)
	if err != nil {
		t.Fatal(err)
	}
	deployID := submit(url, account.Transaction{Kind: account.KindDeploy, Nonce: 1, Fee: assetcap.Units(11_000_000), Payload: &account.DeployPayload{Code: code, GasLimit: 11_000_000}})
	callID := submit(url, account.Transaction{Kind: account.KindCall, Nonce: 2, Fee: assetcap.Units(1_000_000), Payload: &account.CallPayload{Contract: to, Input: incr(7), GasLimit: 1_000_000}})
	deployed, called := receipt(url, deployID), receipt(url, callID)
	if deployed.Status != account.StatusSuccess || deployed.Contract != string(address) {
		t.Fatalf("deploy %+v", deployed)
	}
	var v int64
	if called.Status != account.StatusSuccess || contract.DecodeOutput(called.Output, &v) != nil || v != 7 || len(called.Events) != 1 {
		t.Fatalf("call %+v", called)
	}
	acct := apiCall(t, url+"/v1/accounts/"+hex.EncodeToString(sender[:]), "GET", nil, 200)
	if want := strconv.FormatUint(supply-u64(deployed.Fee)-u64(called.Fee), 10); acct["balance"] != want || acct["nonce"] != "2" {
		t.Fatalf("account %v, want balance %s", acct, want)
	}
	stop()

	// Restart on the same chain with an empty cache: code comes from state.
	graph["contracts"] = map[string]any{"use": "contract/vm", "config": map[string]any{"cacheDir": filepath.Join(work, "cache-2")}}
	url, _, stop = startAPIGraph(t, graph)
	again := receipt(url, submit(url, account.Transaction{Kind: account.KindCall, Nonce: 3, Fee: assetcap.Units(1_000_000), Payload: &account.CallPayload{Contract: to, Input: incr(1), GasLimit: 1_000_000}}))
	if again.Status != account.StatusSuccess || contract.DecodeOutput(again.Output, &v) != nil || v != 8 {
		t.Fatalf("call after restart %+v", again)
	}
	stop()
}

// u64 narrows a test amount; fixtures stay below 2^64.
func u64(a assetcap.Amount) uint64 {
	v, ok := a.Uint64()
	if !ok {
		panic("test amount above 2^64")
	}
	return v
}
