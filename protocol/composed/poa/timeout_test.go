package poa

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"reflect"
	"testing"

	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
)

// TestCV01TimeoutPayload is consensus.md CV-01: the frozen payload bytes and
// a signature that fails under another chain binding.
func TestCV01TimeoutPayload(t *testing.T) {
	payload := TimeoutPayload(130, 0)
	if got := hex.EncodeToString(payload); got != "67636b2d73686172642d74696d656f757400"+"0000000000000082"+"0000000000000000" {
		t.Fatalf("CV-01 payload %s", got)
	}
	pub, priv, _ := ed25519.GenerateKey(nil)
	a, b := core.ID(string(bytes.Repeat([]byte{1}, 32))), core.ID(string(bytes.Repeat([]byte{2}, 32)))
	sig, e := suite.Sign(priv, TimeoutDomain(a), payload)
	if e != nil {
		t.Fatal(e)
	}
	key := signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: pub}
	v := &suite.Verifier{}
	if e = v.Verify(t.Context(), key, TimeoutDomain(a), payload, sig); e != nil {
		t.Fatal(e)
	}
	if e = v.Verify(t.Context(), key, TimeoutDomain(b), payload, sig); e == nil {
		t.Fatal("timeout vote verified under another binding")
	}
	if e = v.Verify(t.Context(), key, TimeoutDomain(a), TimeoutPayload(130, 1), sig); e == nil {
		t.Fatal("timeout vote verified for another view")
	}
}

func TestTimeoutCertificateEncoding(t *testing.T) {
	c := TimeoutCertificate{Height: 130, View: 2, Signers: []byte{0b1010_0000, 0b0000_0001}, Signatures: [][]byte{{1}, {2, 2}, {3}}}
	enc, e := c.Encode()
	if e != nil {
		t.Fatal(e)
	}
	if got := hex.EncodeToString(enc); got != "0000000000000082"+"0000000000000002"+"0002"+"a001"+"0003"+"000101"+"00020202"+"000103" {
		t.Fatalf("encoding %s", got)
	}
	back, e := DecodeTimeoutCertificate(enc)
	if e != nil || back.Height != 130 || back.View != 2 || len(back.Signatures) != 3 {
		t.Fatalf("decode %+v %v", back, e)
	}
	if idx := back.Indices(); len(idx) != 3 || idx[0] != 0 || idx[1] != 2 || idx[2] != 15 {
		t.Fatalf("indices %v", idx)
	}
	for name, bad := range map[string][]byte{
		"trailing":  append(bytes.Clone(enc), 0),
		"truncated": enc[:len(enc)-1],
		"short":     enc[:10],
	} {
		if _, e := DecodeTimeoutCertificate(bad); e == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for name, bad := range map[string]TimeoutCertificate{
		"count":     {Height: 1, Signers: []byte{0b11}, Signatures: [][]byte{{1}}},
		"zero tail": {Height: 1, Signers: []byte{0x80, 0}, Signatures: [][]byte{{1}}},
		"empty":     {Height: 1},
		"empty sig": {Height: 1, Signers: []byte{0x80}, Signatures: [][]byte{{}}},
	} {
		if _, e := bad.Encode(); e == nil {
			t.Errorf("%s encoded", name)
		}
	}
}

func TestConsensusV2AndProposer(t *testing.T) {
	c := ConsensusV2{Height: 130, View: 1, MemberSet: [32]byte{9}}
	enc := c.Encode()
	if hex.EncodeToString(enc[:11]) != hex.EncodeToString([]byte("gck-poa/v2\x00")) || len(enc) != 59 {
		t.Fatalf("encoding %x", enc)
	}
	if back, e := DecodeConsensusV2(enc); e != nil || !reflect.DeepEqual(back, c) {
		t.Fatal("round trip", e)
	}
	if _, e := DecodeConsensusV2(enc[1:]); e == nil {
		t.Fatal("accepted a truncated encoding")
	}
	// v=0 matches the slot rotation (slot−1) mod n; each view shifts by one.
	if Proposer(1, 0, 21) != 0 || Proposer(21, 0, 21) != 20 || Proposer(22, 0, 21) != 0 || Proposer(130, 1, 21) != (129+1)%21 {
		t.Fatal("proposer rotation")
	}
	if Proposer(^uint64(0), ^uint64(0), 21) != int(((^uint64(0)-1)%21+(^uint64(0))%21)%21) {
		t.Fatal("proposer overflow")
	}
}
