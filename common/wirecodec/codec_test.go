package wirecodec

import (
	"bytes"
	"github.com/lengzhao/GoChainKit/cap/asset"
	"testing"
)

func TestCanonical(t *testing.T) {
	for _, bad := range [][]byte{{0x18, 1}, {1, 0}, {0x9f, 1, 0xff}, {0xc0, 1}, {0xa2, 1, 1, 1, 2}, {0x5a, 255, 255, 255, 255}} {
		var v any
		if Unmarshal(bad, &v) == nil {
			t.Fatalf("accepted %x", bad)
		}
	}
	type record struct {
		ID      string
		Balance asset.Amount
		Shares  asset.Shares
	}
	in := record{"\xff\x00", asset.MaxAmount, asset.SharesOf(asset.Units(5))}
	data, err := Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out record
	if err := Unmarshal(data, &out); err != nil || out != in {
		t.Fatalf("%+v %v", out, err)
	}
	a, _ := Marshal(map[string]int{"a": 1, "b": 2})
	b, _ := Marshal(map[string]int{"b": 2, "a": 1})
	if len(a) == 0 || !bytes.Equal(a, b) {
		t.Fatal("unstable map order")
	}
}
