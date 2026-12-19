package powkv_test

import (
	"crypto/ed25519"
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/kv"
	"github.com/lengzhao/GoChainKit/protocol/powkv"
)

func TestKVCompatibility(t *testing.T) {
	want := map[string][2]string{
		"kv/flat/v1":          {"120d67eb055ef5cd84dba6d6abbf9310e56a1cf154ff3c0a6a77467ec3fc66d1", "63a2c8fcbb866c656e26f9cc0ee3c3a2a3a0812f3f420894d42fb104bc966e46"},
		"powkv/flat/v1":       {"32804db58771834f7953f7a190b79be6a1c3ebb468fed74c7f638e44b0ba3de5", "d67e78bd114b25946ef9866dc09148dc3035689f7b54a450728a2c2e1c2d550d"},
		"kv/state-tree/v1":    {"c332936f8439be57aa17ccf9659e952c75157a9af80d5b54709d67d8cd86ee24", "362c28799bb3e8271f4614065240092838d8671d74d643fe40f15f90ce7e812e"},
		"powkv/state-tree/v1": {"ccf07166eb20179ab7dc3938146223a33becec838d37fc1e3e8de64b86a97640", "647ec2007301d10d1ff45bb14ff96e8e2743078e4882b3f50d245a825ffe0849"},
	}
	ctx := t.Context()
	tx := kv.Transaction{ChainID: "compat", Nonce: 1, Key: []byte("key"), Value: []byte("value")}
	if err := tx.Sign(ed25519.NewKeyFromSeed(make([]byte, 32))); err != nil {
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
				t.Fatalf("%s genesis/draft IDs %v", name, ids)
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
				if (err != nil) != (p.Protocol().Name == "powkv") {
					t.Fatalf("%s whitespace: %v", name, err)
				}
			}
		}
	}
}
