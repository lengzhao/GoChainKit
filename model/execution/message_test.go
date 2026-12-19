package execution

import (
	"bytes"
	"testing"

	query "github.com/lengzhao/GoChainKit/cap/query/account"
)

func TestCompactMessageResult(t *testing.T) {
	for i, s := range []string{"success", "failed", "outOfGas"} {
		for _, out := range [][]byte{nil, {5, 6}} {
			b, e := EncodeMessageResult(query.MessageResult{Status: s, GasUsed: 258, Output: out})
			if e != nil || !bytes.Equal(b, append([]byte{byte(i), 0, 0, 0, 0, 0, 0, 1, 2}, out...)) {
				t.Fatal(b, e)
			}
		}
	}
	if _, err := EncodeMessageResult(query.MessageResult{Status: "pending"}); err == nil {
		t.Fatal("pending is a query status")
	}
}

func TestRejectLegacyReceipts(t *testing.T) {
	for _, raw := range [][]byte{{1}, {2, 1}, []byte(`{"status":"success","kind":"transfer"}`), []byte(`{"status":"revert","messages":["AQ=="]}`)} {
		if _, err := DecodeReceipt(raw); err == nil {
			t.Fatalf("accepted receipt %x", raw)
		}
	}
}
