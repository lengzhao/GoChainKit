package audit

import (
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
)

func TestCanonicalSeals(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	members := []validator.Member{{ID: "member", Key: signer.PublicKey{Algorithm: gcked.Algorithm, Bytes: key.Public().(ed25519.PublicKey)}}}
	gen := composed.Envelope{Header: composed.Header{Type: composed.ShardBlockType, Version: composed.ShardHeaderVersion, Binding: make([]byte, 32)}}
	b := composed.Envelope{Header: composed.Header{Type: gen.Header.Type, Version: gen.Header.Version, Binding: gen.Header.Binding, Height: 1, Parent: []byte(gen.ID()), Producer: []byte{0, 0}, Consensus: append([]byte{0, 1}, []byte(shardcap.SetID(members))...)}}
	domain, msg, err := poa.Signing(b.Header)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := gcked.Sign(key, domain, msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		producer, seal []byte
		want           string
	}{
		{"valid", []byte{0, 0}, proof, ""},
		{"wrong member", []byte{0, 1}, proof, "producer index"},
		{"missing", []byte{0, 0}, nil, "without seal"},
		{"invalid", []byte{0, 0}, make([]byte, len(proof)), "seal of"},
		{"placeholder", nil, nil, ""},
		{"signed placeholder", nil, proof, "placeholder block carries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := b
			block.Header.Producer, block.Proof = tc.producer, tc.seal
			_, err := auditChain(context.Background(), members, []core.ID{gen.ID(), block.ID()}, []composed.Envelope{gen, block})
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestAuditRequiresExistingChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chain.db")
	if _, err := openAuditDB(path, "test"); err == nil {
		t.Fatal("accepted missing database")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("created database")
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openAuditDB(path, "test"); err == nil {
		t.Fatal("accepted empty database")
	}
}
