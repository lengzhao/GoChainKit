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

func TestRawBounds(t *testing.T) {
	s, _ := nano.New(nano.Config{})
	for _, v := range []string{"0", "1", "340282366920938463463374607431768211455"} {
		n, e := nano.ParseRaw(v)
		if e != nil || n.String() != v {
			t.Fatalf("%q: %v", v, e)
		}
	}
	for _, v := range []string{"", "00", "01", "-1", "+1", " 1", "340282366920938463463374607431768211456", strings.Repeat("9", 40)} {
		b := stateBlock()
		b.Balance = v
		if _, e := nano.ParseRaw(v); e == nil {
			t.Errorf("parsed %q", v)
		}
		if _, e := s.Encode(b); e == nil {
			t.Errorf("encoded %q", v)
		}
	}
}

// block_create response, block object only: https://docs.nano.org/commands/rpc-protocol/#block_create
const rpcBlock = `{
  "type": "state",
  "account": "nano_3qgmh14nwztqw4wmcdzy4xpqeejey68chx6nciczwn9abji7ihhum9qtpmdr",
  "previous": "F47B23107E5F34B2CE06F562B5C435DF72A533251CB414C51B2B62A8F63A00E4",
  "representative": "nano_1hza3f7wiiqa7ig3jczyxj5yo86yegcmqk3criaz838j91sxcckpfhbhhra1",
  "balance": "1000000000000000000000",
  "link": "19D3D919475DEED4696B5D13018151D1AF88B2BD3BCFF048B45031C1F36D1858",
  "link_as_account": "nano_18gmu6engqhgtjnppqam181o5nfhj4sdtgyhy36dan3jr9spt84rzwmktafc",
  "signature": "3BFBA64A775550E6D49DF1EB8EEC2136DCD74F090E2ED658FBD9E80F17CB1C9F9F7BDE2B93D95558EC2F277FFF15FD11E6E2162A1714731B743D1E941FA4560A",
  "work": "cab7404f0b5449d0"
}`

func TestRPCBlock(t *testing.T) {
	s, _ := nano.New(nano.Config{})
	b, err := s.DecodeRPC([]byte(rpcBlock))
	if err != nil {
		t.Fatal(err)
	}
	if b.Balance != "1000000000000000000000" || b.Work != "cab7404f0b5449d0" {
		t.Fatal(b)
	}
	raw, err := s.Encode(b)
	if err != nil {
		t.Fatal(err)
	}
	if got, e := s.Decode(raw); e != nil || *got != *b {
		t.Fatal(got, e)
	}
	if _, e := s.Decode([]byte(rpcBlock)); e == nil {
		t.Fatal("accepted RPC as canonical")
	}
	if got, e := s.DecodeRPC(append(raw, '\n')); e != nil || *got != *b {
		t.Fatal(got, e)
	}
	small, _ := nano.New(nano.Config{MaxTransactionBytes: len(rpcBlock) - 1})
	if _, e := small.DecodeRPC([]byte(rpcBlock)); e == nil {
		t.Fatal("ignored input limit")
	}
	for name, v := range map[string]string{
		"trailing":      rpcBlock + "{}",
		"link mismatch": strings.Replace(rpcBlock, "19D3", "29D3", 1),
		"leading zero":  strings.Replace(rpcBlock, b.Balance, "01", 1),
		"overflow":      strings.Replace(rpcBlock, b.Balance, "340282366920938463463374607431768211456", 1),
		"duplicate":     strings.Replace(rpcBlock, "{", `{"work":"bad",`, 1),
		"unknown":       strings.Replace(rpcBlock, "{", `{"extra":"1",`, 1),
		"case alias":    strings.Replace(rpcBlock, "{", `{"WORK":"1",`, 1),
		"null account":  strings.Replace(string(raw), "{", `{"link_as_account":null,`, 1),
	} {
		if _, e := s.DecodeRPC([]byte(v)); e == nil {
			t.Errorf("accepted %s", name)
		}
	}
}
