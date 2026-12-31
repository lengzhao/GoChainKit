package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	client "github.com/lengzhao/GoChainKit/client/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/tests/virtualauthn"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	native "github.com/lengzhao/GoChainKit/wallet/account/webauthn"
	"github.com/lengzhao/WalletKit/passkey"
)

func systemParams(values ...string) []json.RawMessage {
	var out []json.RawMessage
	for _, v := range values {
		b, _ := json.Marshal(v)
		out = append(out, b)
	}
	return out
}
func TestSystemSPC(t *testing.T) {
	a := virtualauthn.New("localhost", origin)
	pub, _ := a.Key.PublicKey.Bytes()
	p := query.Platform{ShardCount: 1, Shards: []query.PlatformShard{{ID: 1, Network: "root", Chain: strings.Repeat("ab", 32)}}}
	candidate := strings.Repeat("cd", 32)
	member := suite.Key(ed25519.NewKeyFromSeed(make([]byte, 32)))
	key, err := member.PublicKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	balance, _ := asset.ParseCoins("100")
	for _, tc := range []struct {
		id                system.SystemContract
		method, principal string
		args              []json.RawMessage
	}{
		{system.ShardManager, "CreateShard", "1", systemParams("3")},
		{system.CrossShard, "Transfer", "2", systemParams("2", candidate, "2")},
		{system.Governance, "SetCreateFee", "0", systemParams("5")},
		{system.Election, "Register", "1", systemParams("member", fmt.Sprintf("%x", key.Bytes), strings.Repeat("00", 64), "0")},
		{system.Election, "Delegate", "3", systemParams(candidate, "3", "0")},
		{system.Election, "Unbond", "0", systemParams(candidate, "123")},
		{system.Election, "Redeem", "0", systemParams(candidate, "1")},
		{system.Election, "Resign", "0", nil},
	} {
		t.Run(tc.method, func(t *testing.T) {
			target := tc.id.Address()
			call, amount, err := wallet.BuildSystemCall(1, target, tc.method, tc.args, asset.Coin)
			if err != nil || amount.Coins() != tc.principal {
				t.Fatal(amount, err)
			}
			tx := account.Transaction{Shard: account.ShardID(1), Nonce: 1, PublicKey: pub, Call: call, Allowance: amount}
			if tc.method == "Register" {
				v, _ := tx.Native()
				if err := v.SignCandidate(t.Context(), member, p.ChainID(1), suite.Verifier{}); err != nil {
					t.Fatal(err)
				}
				tx.Call, err = v.Encode()
				if err != nil {
					t.Fatal(err)
				}
			}
			pay, review, err := quoteSnapshot(native.Preparation{Platform: &p, Tx: tx, Balance: balance}, nil, nil)
			if err != nil || pay.PayeeName != fmt.Sprintf("%s@%x", tc.method, target) || !strings.Contains(review, wallet.NativeABI(target).Hash()) {
				t.Fatal(review, err)
			}
			signed, err := native.Finish(pay, a.ID, spcAssert(t, a, native.PaymentRequest(pay, a.ID), nil, nil))
			if err != nil {
				t.Fatal(err)
			}
			final, err := wallet.DecodeSigned(signed)
			if err != nil || final.VerifySPC(p.ChainID(1)) != nil {
				t.Fatal("verification", err)
			}
			if tc.method == "Register" {
				v, _ := final.Native()
				if err = system.New(nil, suite.Verifier{}).Verify(t.Context(), v, p.ChainID(1)); err != nil {
					t.Fatal(err)
				}
			}
			final.Allowance = asset.Units(100)
			if _, err = final.SPC(p.ChainID(1)); err == nil {
				t.Fatal("unrelated allowance")
			}
		})
	}
}
func TestLiveCreateShardSPC(t *testing.T) {
	if os.Getenv("GCK_LIVE_CREATE_SHARD") != "1" {
		t.Skip("requires a disposable two-shard network")
	}
	t.Setenv("GCK_DEV_SPC", "1/CALL")
	s := newServer()
	s.gw.BaseURL = "http://127.0.0.1:31902"
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	call := func(op string, q request) any {
		out, err := s.call(ctx, op, q)
		if err != nil {
			t.Fatalf("%s %v", op, err)
		}
		return out
	}
	a := virtualauthn.New("localhost", origin)
	r := call("register", request{}).(object)
	user := call("registered", request{ID: r["id"].(string), Credential: a.Create(r["options"].(*protocol.CredentialCreation))}).(object)
	q := request{Token: user["token"].(string), Shard: 1}
	fund := call("faucet", q).(gateway.Admission)
	if _, err := s.gw.Wait(ctx, fund.ID, 1); err != nil {
		t.Fatal(err)
	}
	q.Contract = &contractInput{Shard: 1, Op: "CALL", Target: fmt.Sprintf("%x", system.ShardManager.Address()), Method: "CreateShard", Params: systemParams("3")}
	info := call("inspect", q).(object)
	q.Contract.ABIHash = info["hash"].(string)
	for _, f := range info["methods"].([]wallet.SystemFunction) {
		if f.Name == "CreateShard" {
			q.Contract.Gas = f.Gas
		}
	}
	prep := call("prepare", q).(object)
	proof := spcAssert(t, a, prep["payment"].(*passkey.PaymentRequest), user["meta"].(metadata).Handle, nil)
	admission := call("submit", request{ID: prep["id"].(string), Credential: proof}).(gateway.Admission)
	t.Log(admission.ID)
	if _, err := s.gw.Wait(ctx, admission.ID, 1); err != nil {
		t.Fatal(err)
	}
	out := call("receipt", request{ID: admission.ID, Shard: 1}).(object)
	if receipt := out["receipt"].(client.Receipt); receipt.Status != account.StatusSuccess {
		t.Fatal(receipt)
	}
}

func TestSystemForms(t *testing.T) {
	var who asset.Address
	who[0] = 1
	state := wallet.SystemState{Shard: 2, Fee: asset.Coin, Sender: who}
	for _, f := range wallet.NativeABI(system.Governance.Address()).Functions {
		if state.Reason(f) == "" {
			t.Fatal("governance on child")
		}
		if f.View {
			continue
		}
		state.Shard = 1
		if state.Reason(f) == "" {
			t.Fatal("governance disabled")
		}
		state.Governor = who
		if state.Reason(f) != "" {
			t.Fatal("governor rejected")
		}
		state.Shard = 2
	}
	if _, _, err := wallet.BuildSystemCall(1, system.ShardManager.Address(), "CreateShard", systemParams("3", "1"), asset.Coin); err == nil {
		t.Fatal("manual burn accepted")
	}
	if _, _, err := wallet.BuildSystemCall(1, system.ShardManager.Address(), "CreateShard", systemParams("3"), asset.Amount{}); err == nil {
		t.Fatal("missing fee accepted")
	}
	if checkSource("package contract\nfunc Bad(") == nil || checkSource("package contract") != nil {
		t.Fatal("source syntax")
	}
}
func TestElectionForms(t *testing.T) {
	a := virtualauthn.New("localhost", origin)
	pub, _ := a.Key.PublicKey.Bytes()
	owner, _ := wallet.SPCAddress(pub)
	candidate := strings.Repeat("ab", 32)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case fmt.Sprintf("/v1/shards/2/system/%x/GetElection", system.Election.Address()):
			fmt.Fprint(w, `{"result":{"config":{"minSelfStake":"321"}}}`)
		case fmt.Sprintf("/v1/shards/2/election/vaults/%s/holders/%x", candidate, owner):
			fmt.Fprint(w, `{"holding":{"active":"35","value":"123","tickets":[{"number":1,"redeemed":true},{"number":9007199254740993,"value":"4","unlock":77}]}}`)
		default:
			t.Error(r.URL)
			http.NotFound(w, r)
		}
	}))
	defer h.Close()
	s := newServer()
	s.gw.BaseURL = h.URL
	for _, f := range wallet.NativeABI(system.Election.Address()).Functions {
		if f.Name != "Register" {
			continue
		}
		if len(f.Inputs) != 4 {
			t.Fatal(f)
		}
		amt, err := s.systemQuote(t.Context(), wallet.SystemState{Shard: 1}, f, systemParams("m", "key", "proof", "2"))
		if err != nil || amt != asset.Units(321) {
			t.Fatal(amt, err)
		}
	}
	got, err := s.electionOptions(t.Context(), pub, &contractInput{Shard: 2, Target: candidate})
	if err != nil {
		t.Fatal(err)
	}
	data := got.(object)
	tickets := data["tickets"].([]object)
	if data["shares"] != "35" || len(tickets) != 1 || tickets[0]["number"] != "9007199254740993" {
		t.Fatal(data)
	}
}
