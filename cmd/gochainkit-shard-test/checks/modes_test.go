package checks

import (
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/nodeapi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"strings"
	"testing"
)

// TestModesSignerCheckRejectsMissingProof is the review reproduction: a
// normal header naming an authorized producer without a proof must fail.
func TestModesSignerCheckRejectsMissingProof(t *testing.T) {
	idx := string([]byte{0, 0})
	members := map[string]bool{idx: true}
	makeHeader := func(producer, proof []byte) nodeapi.Header {
		env := composed.Envelope{Header: composed.Header{Type: composed.ShardBlockType, Version: composed.ShardHeaderVersion, Height: 1, Producer: producer}, Proof: proof}
		raw, err := wirecodec.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		h, err := nodeapi.DecodeHeader("x", raw)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if signerProblem(makeHeader([]byte(idx), nil), members) != "normal block without proof" {
		t.Fatal("missing proof accepted")
	}
	if signerProblem(makeHeader([]byte(idx), []byte{1}), members) != "" {
		t.Fatal("valid proof rejected")
	}
	if !strings.Contains(signerProblem(makeHeader([]byte{0, 1}, []byte{1}), members), "not authorized") {
		t.Fatal("foreign producer accepted")
	}
	if signerProblem(makeHeader(nil, []byte{1}), members) != "placeholder block carries a proof" || signerProblem(makeHeader(nil, nil), members) != "" {
		t.Fatal("placeholder block signature")
	}
}
