package accountwallet_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	cap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	_ "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	wk "github.com/lengzhao/WalletKit"
	keycap "github.com/lengzhao/WalletKit/cap/keystore"
	"github.com/lengzhao/WalletKit/keystore"
	suite "github.com/lengzhao/WalletKit/keystore/ed25519"
	custody "github.com/lengzhao/WalletKit/keystore/signer"
	"github.com/lengzhao/WalletKit/spc"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
	"github.com/lengzhao/pluginkit/config"
)

// The encrypted record and canonical transaction vectors were generated with
// the pre-migration GoChainKit implementation using a public test seed.
const legacyRecord = "ARiAgvTGtsTc8YWx2UFmooXmrNIKVYWvNhA+KURzLvDao+jkTN06aKbg04JViylOCuYusNYsxrbjZ0DowWHgvN6QavKRlNRlruG9AX+D4o6LN781ijv2/pTTZjZrI1OE5G/q7RCGHCRHh5sVfg=="

type testSecret struct{}

func (testSecret) Secret(context.Context) ([]byte, error) { return []byte("compat-fixture"), nil }

type externalStore struct{ keycap.Store }
type externalSigner struct{ cap.Signer }

func (s *externalSigner) Sign(ctx context.Context, d cap.Domain, p []byte) ([]byte, error) {
	if d != account.Domain(core.ID("\x01")) {
		return nil, errors.New("unexpected chain or purpose")
	}
	return s.Signer.Sign(ctx, d, p)
}

func init() {
	pluginkit.Register("test/wk-old-store", func(c keystore.FileConfig, _ struct{}) (*externalStore, error) {
		store, err := keystore.NewEncryptedFile(c, testSecret{})
		if err != nil {
			return nil, err
		}
		return &externalStore{store}, nil
	})
	pluginkit.Register("test/wk-sign", func(c custody.Config, d custody.Deps) (*externalSigner, error) {
		s, err := custody.New[core.ID](c, d)
		if err != nil {
			return nil, err
		}
		return &externalSigner{s}, nil
	})
}

func TestLegacyStoreAndExternalSigningGraph(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(legacyRecord)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "6f6c64.key")
	if err = os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	p := query.Platform{ShardCount: 2, Shards: []query.PlatformShard{{ID: 1, Network: "root", Chain: "01"}, {ID: 2, Network: "child", Chain: "02"}}}
	dst := uint64(2)
	for _, plugin := range []string{"keystore/signer", "test/wk-sign"} {
		graph := map[string]any{
			"storage":  config.PluginUse{Use: "test/wk-old-store", Config: map[string]any{"directory": dir}},
			"provider": config.PluginUse{Use: plugin, Config: map[string]any{"keyID": "old"}, Deps: map[string]any{"store": "storage"}},
		}
		s, _, err := build.Build[cap.Signer](t.Context(), graph, "provider")
		if err != nil {
			t.Fatal(err)
		}
		w, err := wallet.New(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(w.Addr[:]) != "b600306cfa76723fdec395e53a9b3d9fdb78b1e2d7a23c32fcbcd2dc6d0c4092" {
			t.Fatal("legacy address changed")
		}
		for _, v := range []struct {
			target   *uint64
			id, data string
		}{
			{nil, "4374ea090ab48098d745aebd171dee803294a05bf1b07446546555d49047739b", "fc08ade1ae11667d9fce5f5f0dc8c4a28e04fa2f06f99fb31f91acd379a4cc7a"},
			{&dst, "22ee07a62f84d479f4fdd7d6a3030bb126f62a04004ce8cc53a32bd63be07e44", "2c8e3963f6bc58ae7c763ef874f93061b4f91aeb715dbe83c7a41ac70d284812"},
		} {
			tx := w.Transfer(asset.Address{1}, asset.Units(8), asset.Units(2), 1, v.target)
			signed, err := w.Sign(t.Context(), &p, 1, tx)
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256([]byte(signed.Data))
			if signed.ID != v.id || hex.EncodeToString(digest[:]) != v.data {
				t.Fatalf("%s changed signed bytes or transaction ID", plugin)
			}
		}
	}
	after, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(raw, after) {
		t.Fatal("legacy record rewritten", err)
	}
	platform := make([]byte, 32)
	e, err := account.New(account.Config{Network: account.ShardNetwork(platform, 1), Shard: &account.ShardConfig{Platform: platform, ID: 1}, Signatures: suite.Verifier[core.ID]{}})
	if err != nil {
		t.Fatal(err)
	}
	if e.Protocol().Version != "1+spc-localhost-18725-gck18/v3" {
		t.Fatal(e.Protocol())
	}
}

type invalidSigner struct{ cap.Signer }

func (invalidSigner) Sign(context.Context, cap.Domain, []byte) ([]byte, error) {
	return []byte("bad proof"), nil
}

func TestExternalSignerCannotPublishInvalidProof(t *testing.T) {
	tx := account.Transaction{Shard: account.ShardID(1), Nonce: 1, Call: account.TransferCall(asset.Address{2}, asset.Units(1))}
	key := suite.Key[core.ID](ed25519.NewKeyFromSeed(make([]byte, 32)))
	if err := tx.Sign(t.Context(), invalidSigner{key}, "chain"); !errors.Is(err, wk.ErrInvalidProof) || tx.PublicKey != nil || tx.Signature != nil {
		t.Fatal("failed signature changed transaction", err)
	}
}

type deviceFunc func(context.Context, spc.SPCDisplay) (spc.Assertion, error)

func (f deviceFunc) Confirm(ctx context.Context, d spc.SPCDisplay) (spc.Assertion, error) {
	return f(ctx, d)
}

func TestReplaceNativeSPCDevice(t *testing.T) {
	raw, err := os.ReadFile("../../model/account/testdata/spc.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors map[string]struct {
		Chain           string
		Payload, Signed []byte
	}
	if err = json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"CALL", "PUBLISH", "DEPLOY"} {
		t.Run(op, func(t *testing.T) {
			v := vectors[op]
			var tx, signed account.Transaction
			var proof spc.Assertion
			if err := wirecodec.Unmarshal(v.Payload, &tx); err != nil {
				t.Fatal(err)
			}
			if err := wirecodec.Unmarshal(v.Signed, &signed); err != nil {
				t.Fatal(err)
			}
			if err := wirecodec.Unmarshal(signed.Signature, &proof); err != nil {
				t.Fatal(err)
			}
			platform := query.Platform{Shards: []query.PlatformShard{{ID: 1, Chain: hex.EncodeToString([]byte(v.Chain))}}}
			pay, err := wallet.PrepareSPCTransaction(&platform, tx)
			if err != nil {
				t.Fatal(err)
			}
			expected := bytes.Clone(pay.Challenge)
			pay.Challenge[0] ^= 1
			tx.Args[0] ^= 1
			calls := 0
			dev := deviceFunc(func(ctx context.Context, display spc.SPCDisplay) (spc.Assertion, error) {
				calls++
				if !bytes.Equal(expected, display.Challenge) {
					t.Fatal("device received modified challenge")
				}
				return proof, nil
			})
			out, err := pay.Sign(t.Context(), dev)
			if err != nil || out.Data != base64.StdEncoding.EncodeToString(v.Signed) || calls != 1 {
				t.Fatalf("device mismatch: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if out, err = pay.Sign(ctx, dev); !errors.Is(err, context.Canceled) || calls != 1 || out.Data != "" {
				t.Fatal("cancelled request prompted or signed")
			}
			reject := deviceFunc(func(context.Context, spc.SPCDisplay) (spc.Assertion, error) { return spc.Assertion{}, wk.ErrRejected })
			if out, err = pay.Sign(t.Context(), reject); !errors.Is(err, wk.ErrRejected) || out.ID != "" {
				t.Fatal("device rejection lost")
			}
			proof.Signature[0] ^= 1
			if out, err = pay.Sign(t.Context(), dev); err == nil || out.ID != "" {
				t.Fatal("accepted modified proof")
			}
		})
	}
}
