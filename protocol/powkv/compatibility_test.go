package powkv_test

import (
	"crypto/ed25519"
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/kv"
	"github.com/lengzhao/GoChainKit/protocol/powkv"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

func TestKVCompatibility(t *testing.T) {
	want := map[string][2]string{
		"kv/flat/v1":          {"e95586cb8dd3a0d829fdf0477c25b2995f9aca34c93875a32e74e98f2d061e7e", "81d933277ea42b4761b4a7e3afc4b3e25a3f9305d5952685e841a2cb7980eb08"},
		"powkv/flat/v1":       {"b368dff80d9416d21cb508073ae4e8675669d4a95b778744996b6dc9eb5c821f", "870f7fedc73892aa819ba635b42de05d6f0c7a720148b179baf75db9067a97e5"},
		"kv/state-tree/v1":    {"08a74f7f3f9491f110c39649d11089e1d8569e419d7c2485248ec1833966c1d4", "69aefb51cb00e0ab2365d7ab899ff8d6eb3509f81951884877bfa9451ce89d10"},
		"powkv/state-tree/v1": {"cefd8ff4890efa5f0bc07890a87fad8f55185334af6aec8606a63c2789b48947", "a70d281ea3d2f810214d939815890e5989f7542675da5e4e5ea29baffbccb925"},
	}
	ctx := t.Context()
	tx := kv.Transaction{ChainID: "compat", Nonce: 1, Key: []byte("key"), Value: []byte("value")}
	if err := tx.Sign(t.Context(), signertest.Local(ed25519.NewKeyFromSeed(make([]byte, 32)))); err != nil {
		t.Fatal(err)
	}
	wrapped, err := kv.WrapTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, scheme := range []string{"flat/v1", "state-tree/v1"} {
		plain, err := kv.New(kv.Config{ChainID: "compat", StateCommitment: scheme})
		if err != nil {
			t.Fatal(err)
		}
		work, err := powkv.New(powkv.Config{ChainID: "compat", StateCommitment: scheme})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []core.Protocol{plain, work} {
			name := p.Protocol().Name + "/" + scheme
			g, _, err := p.Genesis(ctx)
			if err != nil {
				t.Fatal(err)
			}
			d, err := p.Draft(ctx, g, []core.Transaction{wrapped})
			if err != nil {
				t.Fatal(err)
			}
			if ids := [2]string{fmt.Sprintf("%x", g.ID()), fmt.Sprintf("%x", d.ID())}; ids != want[name] {
				t.Errorf("%s genesis/draft IDs %v", name, ids)
			}
			raw, err := p.EncodeTransaction(wrapped)
			if err != nil {
				t.Fatal(err)
			}
			block, err := p.EncodeBlock(d)
			if err != nil {
				t.Fatal(err)
			}
			trusted := p.(core.TrustedDecoder)
			_, e1 := p.DecodeTransaction(append(raw, ' '))
			_, e2 := trusted.DecodeTrustedTransaction(append(raw, ' '))
			_, e3 := p.DecodeBlock(append(block, ' '))
			_, e4 := trusted.DecodeTrustedBlock(append(block, ' '))
			for _, err := range []error{e1, e2, e3, e4} {
				if err == nil {
					t.Fatalf("%s accepted trailing bytes: %v", name, err)
				}
			}
		}
	}
}
