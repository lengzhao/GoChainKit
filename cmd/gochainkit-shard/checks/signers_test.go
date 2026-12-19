package checks

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"

	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/nodeapi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
)

func testKey(seed string) ed25519.PrivateKey {
	s := sha256.Sum256([]byte(seed))
	return ed25519.NewKeyFromSeed(s[:])
}

func sealed(t *testing.T, producer string, key ed25519.PrivateKey) composed.Envelope {
	t.Helper()
	env := composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Height: 7, Parent: []byte{1}, Producer: []byte(producer), StateRoot: []byte{2}}}
	domain, payload, e := poa.Signing(env.Header)
	if e != nil {
		t.Fatal(e)
	}
	sig, e := gcked.Sign(key, domain, payload)
	if e != nil {
		t.Fatal(e)
	}
	env.Proof = sig
	return env
}

// TestAuditBlockLevels separates the authorized list, the presence of a
// proof and its verification; every failure is reported.
func TestAuditBlockLevels(t *testing.T) {
	ctx := context.Background()
	own, other := testKey("s1-v00"), testKey("s2-v00")
	members := map[string]signcap.PublicKey{"s1-v00": {Algorithm: gcked.Algorithm, Bytes: own.Public().(ed25519.PublicKey)}}
	valid := sealed(t, "s1-v00", own)
	if a := auditBlock(ctx, members, valid); a.problem != "" || !a.listed || !a.proof || !a.verified {
		t.Fatalf("valid block: %+v", a)
	}
	type check struct {
		env           composed.Envelope
		listed, proof bool
		want          string
	}
	noProof := valid
	noProof.Proof = nil
	tampered := sealed(t, "s1-v00", own)
	tampered.Proof[0] ^= 1
	cases := map[string]check{
		"normal block without proof": {noProof, true, false, "without proof"},
		"tampered proof":             {tampered, true, true, "does not verify"},
		"listed name, another key":   {sealed(t, "s1-v00", other), true, true, "does not verify"},
		"unauthorized producer":      {sealed(t, "s2-v00", other), false, true, "not an authorized member"},
		"empty block with proof":     {composed.Envelope{Header: composed.Header{Height: 8}, Proof: []byte{1}}, false, true, "empty block carries a proof"},
	}
	for name, c := range cases {
		a := auditBlock(ctx, members, c.env)
		if !strings.Contains(a.problem, c.want) || a.listed != c.listed || a.proof != c.proof || a.verified {
			t.Errorf("%s: %+v", name, a)
		}
	}
	if a := auditBlock(ctx, members, composed.Envelope{Header: composed.Header{Height: 8}}); a.problem != "" || !a.empty {
		t.Fatalf("unsigned empty block: %+v", a)
	}
}

// TestModesSignerCheckRejectsMissingProof is the review reproduction: a
// normal header naming an authorized producer without a proof must fail.
func TestModesSignerCheckRejectsMissingProof(t *testing.T) {
	idx := string([]byte{0, 0})
	members := map[string]bool{idx: true}
	makeHeader := func(producer, proof []byte) nodeapi.Header {
		env := composed.Envelope{Header: composed.Header{Version: composed.ShardHeaderVersion, Height: 1, Producer: producer}, Proof: proof}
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
	if signerProblem(makeHeader(nil, []byte{1}), members) != "empty block carries a proof" || signerProblem(makeHeader(nil, nil), members) != "" {
		t.Fatal("empty block signature")
	}
}

func TestSignerFilesRequireExistingDatabases(t *testing.T) {
	dir := t.TempDir()
	files := map[string]any{}
	for _, name := range []string{"chain.db", "neighbor.db"} {
		path := filepath.Join(dir, name)
		files[name] = map[string]any{"use": "storage/backend/bolt", "config": map[string]any{"path": path}}
		if err := checkSignerFiles(files); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("missing %s: %v", name, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("created %s", path)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if checkSignerFiles(files) == nil {
			t.Fatal("accepted empty file")
		}
		if err := os.WriteFile(path, []byte("placeholder"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkSignerFiles(files); err != nil {
		t.Fatal(err)
	}
}
