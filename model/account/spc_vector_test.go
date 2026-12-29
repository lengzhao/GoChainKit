package account_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/storage/journal"
)

// Synthetic authenticator fixtures. Contract packages exercise the wire format only.
func TestSPCVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/spc.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors map[string]struct {
		Chain           core.ID
		Payload, Signed []byte
		Display         account.SPCDisplay
	}
	if err = json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"TRANSFER", "CALL", "PUBLISH", "DEPLOY"} {
		t.Run(op, func(t *testing.T) {
			v := vectors[op]
			var tx account.Transaction
			if err := wirecodec.Unmarshal(v.Signed, &tx); err != nil {
				t.Fatal(err)
			}
			if op == "CALL" {
				checkSPCPolicy(t, v.Signed, v.Chain)
				x := tx
				x.Allowance, err = asset.ParseAmount("340282366920938463463374607431768211455")
				if err != nil {
					t.Fatal(err)
				}
				if _, err = x.SPC(v.Chain); err == nil {
					t.Fatal("overflow")
				}
				x = tx
				x.MaxFee = asset.Amount{}
				if _, err = x.SPC(v.Chain); err == nil {
					t.Fatal("zero fee")
				}
				x = tx
				x.Shard = account.ShardID(2)
				child, err := x.SPC(v.Chain)
				if err != nil || child.InstrumentName != "GCK S2 Max debit" {
					t.Fatal(child, err)
				}
			}
			unsigned := tx
			unsigned.Signature = nil
			payload, err := unsigned.SigningPayload()
			if err != nil || !bytes.Equal(payload, v.Payload) {
				t.Fatal("payload", err)
			}

			d, err := tx.SPC(v.Chain)
			if err != nil || !reflect.DeepEqual(d, v.Display) {
				t.Fatal(d, err)
			}
			if op != "TRANSFER" {
				want := fmt.Sprintf("%s %x", tx.Method, sha256.Sum256(tx.Args))
				if op == "CALL" {
					want = fmt.Sprintf("%s@%x", tx.Method, tx.Contract[:])
				}
				if d.PayeeName != want {
					t.Fatal(d.PayeeName)
				}
			}
			if err := tx.VerifySPC(v.Chain); err != nil {
				t.Fatal(err)
			}
			if tx.VerifySPC("other") == nil {
				t.Fatal("wrong genesis accepted")
			}

			for field, mutate := range map[string]func(*account.Transaction){
				"shard":     func(x *account.Transaction) { x.Shard = account.ShardID(2) },
				"nonce":     func(x *account.Transaction) { x.Nonce++ },
				"key":       func(x *account.Transaction) { x.PublicKey = bytes.Clone(x.PublicKey); x.PublicKey[3] ^= 1 },
				"target":    func(x *account.Transaction) { x.Contract[0] ^= 1 },
				"method":    func(x *account.Transaction) { x.Method = "Other" },
				"args":      func(x *account.Transaction) { x.Args = append(bytes.Clone(x.Args), 0) },
				"allowance": func(x *account.Transaction) { x.Allowance = asset.Units(8) },
				"gas":       func(x *account.Transaction) { x.GasLimit++ },
				"fee":       func(x *account.Transaction) { x.MaxFee = asset.Units(5) },
			} {
				x := tx
				mutate(&x)
				if x.VerifySPC(v.Chain) == nil {
					t.Error(field)
				}
			}
		})
	}
}

func checkSPCPolicy(t *testing.T, raw []byte, chain core.ID) {
	ctx := t.Context()
	rt, err := contract.Open(ctx, contract.Config{CacheDir: t.TempDir(), Timeout: testTimeout})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop(ctx)
	j, err := journal.New(journal.Config{})
	if err != nil {
		t.Fatal(err)
	}
	platform := make([]byte, 32)
	cfg := account.Config{Network: account.ShardNetwork(platform, 1), Shard: &account.ShardConfig{Platform: platform, ID: 1}, Signatures: gcked.Verifier{}, SPCContracts: true}
	if _, err := account.New(cfg); err == nil {
		t.Fatal("enabled without contracts")
	}
	cfg.Contracts = &account.ContractConfig{Runtime: rt, Journals: j}
	var legacy string
	for _, enabled := range []bool{false, true} {
		cfg.SPCContracts = enabled
		e, err := account.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err = e.BindChain(chain); err != nil {
			t.Fatal(err)
		}
		version := e.Protocol().Version
		if !enabled {
			legacy = version
			if !strings.HasSuffix(legacy, "+spc-localhost-18725-gck18/v3") {
				t.Fatal(legacy)
			}
		} else if version != legacy+"+spc-contract-localhost-18725-gck18-max-debit/v3/S1" {
			t.Fatal(version)
		}
		tx, err := e.DecodeTransaction(raw)
		if err == nil {
			err = e.ValidateTransaction(ctx, tx)
		}
		if (err == nil) != enabled {
			t.Fatal(enabled, err)
		}
	}
}
