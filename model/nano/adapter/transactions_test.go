package nano_test

import (
	"strings"
	"testing"

	nano "github.com/lengzhao/GoChainKit/model/nano/adapter"
)

const genesis = "nano_3t6k35gi95xu6tergt6p69ck76ogmitsa8mnijtpxm9fkcm736xtoncuohr3"

func stateBlock() *nano.Block {
	return &nano.Block{
		Type: "state", Account: genesis, Previous: strings.Repeat("0", 64),
		Representative: genesis, Balance: "1" + strings.Repeat("0", 30),
		Link: strings.Repeat("0", 64), Signature: strings.Repeat("a", 128), Work: strings.Repeat("0", 16),
	}
}

func TestAddressVectors(t *testing.T) {
	pub, err := nano.AddressToPublicKey(genesis)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := nano.PublicKeyToAddress(pub); err != nil || got != genesis {
		t.Fatalf("round trip: %s %v", got, err)
	}
	legacy := "xrb_" + strings.TrimPrefix(genesis, "nano_")
	if got, err := nano.AddressToPublicKey(legacy); err != nil || string(got) != string(pub) {
		t.Fatalf("legacy address: %v", err)
	}
	if _, err := nano.AddressToPublicKey(genesis[:len(genesis)-1] + "4"); err == nil {
		t.Fatal("accepted address with changed checksum")
	}
}

func TestNativeRoundTripAndBounds(t *testing.T) {
	s, err := nano.New(nano.Config{})
	if err != nil {
		t.Fatal(err)
	}
	b := stateBlock()
	raw, err := s.Encode(b)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := s.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if *decoded != *b {
		t.Fatal("state block changed")
	}
	if _, err = s.Decode(append(raw, 0)); err == nil {
		t.Fatal("accepted trailing bytes")
	}
	bad := *b
	bad.Balance = "1.5"
	if _, err = s.Encode(&bad); err == nil {
		t.Fatal("accepted float balance")
	}
	bad = *b
	bad.Account = genesis[:len(genesis)-1] + "4"
	if _, err = s.Encode(&bad); err == nil {
		t.Fatal("accepted invalid account")
	}
	small, _ := nano.New(nano.Config{MaxTransactionBytes: 1})
	if _, err = small.Encode(b); err == nil {
		t.Fatal("encode budget ignored")
	}
	if _, err = small.Decode(raw); err == nil {
		t.Fatal("decode budget ignored")
	}
	if _, err = nano.New(nano.Config{MaxTransactionBytes: -1}); err == nil {
		t.Fatal("invalid configuration accepted")
	}
	amount, err := nano.ParseRaw("133000000000000000000000000000000000000")
	if err != nil || amount.String() != "133000000000000000000000000000000000000" {
		t.Fatalf("raw amount: %v %v", amount, err)
	}
	if _, err = nano.ParseRaw("1e30"); err == nil {
		t.Fatal("accepted non-decimal raw amount")
	}
}
