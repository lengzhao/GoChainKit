// Package authority generates an operator-owned, single-authority (PoA)
// development chain configuration and its consensus key.
package authority

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"

	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	secret "github.com/lengzhao/GoChainKit/keystore/secret"
	"gopkg.in/yaml.v3"
)

// Initialize creates an operator-owned, single-authority development chain in
// dir and returns the generated node configuration path. It refuses to merge with an existing directory, including symlinks.
// On failure it leaves any created data for operator inspection, never deletes it.
func Initialize(ctx context.Context, dir string, genesis int64) (string, error) {
	dir, e := filepath.Abs(dir)
	if e != nil {
		return "", e
	}
	source, _ := secret.NewEnvironment(secret.Config{Environment: "GOCHAINKIT_KEYSTORE_PASSWORD"}, struct{}{})
	password, e := source.Secret(ctx)
	clear(password)
	if e != nil {
		return "", e
	}
	if e = os.MkdirAll(filepath.Dir(dir), 0700); e != nil {
		return "", e
	}
	if e = os.Mkdir(dir, 0700); e != nil {
		return "", e
	}
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		return "", e
	}
	defer clear(key)
	keys, e := keystore.NewEncryptedFile(keystore.FileConfig{Directory: filepath.Join(dir, "keys")}, source)
	if e != nil {
		return "", e
	}
	if e = keys.Create(ctx, "consensus", key); e != nil {
		return "", e
	}
	id := hex.EncodeToString(pub)
	member := valcap.Member{ID: core.ID(id), Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: pub}}
	cfg := Configuration(dir, genesis, member)
	data, e := yaml.Marshal(cfg)
	if e != nil {
		return "", e
	}
	path := filepath.Join(dir, "node.yaml")
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return "", e
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if syncErr != nil {
		return "", syncErr
	}
	return path, closeErr
}
func plugin(use string, config, deps any) map[string]any {
	p := map[string]any{"use": use}
	if config != nil {
		p["config"] = config
	}
	if deps != nil {
		p["deps"] = deps
	}
	return p
}

// Configuration is the generated plugin graph. It wires api/http/ops and one
// api/metrics registry into every reporting component.
func Configuration(dir string, genesis int64, member valcap.Member) map[string]any {
	m := func(kv ...string) map[string]string {
		out := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}
	p := map[string]any{
		"model":       plugin("model/account", map[string]any{}, m("signatures", "verifier")),
		"members":     plugin("protocol/composed/poa/members", map[string]any{"members": []valcap.Member{member}}, nil),
		"verifier":    plugin("keystore/ed25519/verifier", nil, nil),
		"rule":        plugin("protocol/composed/poa/rules", map[string]any{"genesisTime": genesis, "slotSeconds": 2}, m("members", "members", "verifier", "verifier")),
		"choice":      plugin("protocol/composed/poa/choice", nil, m("members", "members", "verifier", "verifier")),
		"protocol":    plugin("protocol/composed", map[string]any{"network": "authority-dev", "genesisTime": genesis, "producer": hex.EncodeToString([]byte(member.ID)), "stateCommitment": "state-tree/v1"}, m("model", "model", "rule", "rule", "choice", "choice")),
		"backend":     plugin("storage/backend/bolt", map[string]any{"path": filepath.Join(dir, "chain.db")}, nil),
		"metrics":     plugin("api/metrics", nil, nil),
		"ledger":      plugin("storage/kv", nil, m("protocol", "protocol", "backend", "backend", "observer", "metrics")),
		"pool":        plugin("mempool/memory", map[string]any{"maxTransactions": 1000, "maxBytes": 16777216}, m("protocol", "protocol", "ledger", "ledger", "observer", "metrics")),
		"executor":    plugin("protocol/composed/executor", nil, m("protocol", "protocol", "history", "ledger")),
		"selector":    plugin("builder/selector/fifo", nil, m("protocol", "protocol")),
		"builder":     plugin("builder/basic", map[string]any{"maxTransactionBytes": 1048576}, m("protocol", "protocol", "ledger", "ledger", "pool", "pool", "executor", "executor", "selector", "selector")),
		"host":        plugin("node/coordinator", nil, m("protocol", "protocol", "ledger", "ledger", "builder", "builder", "executor", "executor", "pool", "pool")),
		"key-secret":  plugin("keystore/secret/env", map[string]any{"environment": "GOCHAINKIT_KEYSTORE_PASSWORD"}, nil),
		"keys":        plugin("keystore/encrypted-file", map[string]any{"directory": filepath.Join(dir, "keys")}, m("secret", "key-secret")),
		"signer":      plugin("keystore/signer", map[string]any{"keyID": "consensus"}, m("store", "keys")),
		"producer":    plugin("protocol/composed/poa/sealer", map[string]any{"slotFile": filepath.Join(dir, "sealer-slot.cbor")}, m("rule", "rule", "signer", "signer", "observer", "metrics")),
		"voter":       plugin("protocol/composed/poa/voter", map[string]any{"lockFile": filepath.Join(dir, "vote-lock.cbor"), "evidenceFile": filepath.Join(dir, "evidence.cborseq")}, m("choice", "choice", "ledger", "ledger", "router", "router", "signer", "signer", "rules", "rule", "inputs", "protocol")),
		"identity":    plugin("network/identity", map[string]any{"keyID": "p2p"}, m("store", "keys")),
		"network":     plugin("network/libp2p", map[string]any{"listen": []string{"/ip4/127.0.0.1/tcp/0"}, "seeds": []string{}}, m("protocol", "protocol", "identity", "identity")),
		"importer":    plugin("replication/importer", nil, m("protocol", "protocol", "ledger", "ledger", "executor", "executor", "pool", "pool", "observer", "metrics")),
		"router":      plugin("network/router", map[string]any{}, m("network", "network")),
		"replication": plugin("replication/sync", map[string]any{"interval": "200ms"}, m("protocol", "protocol", "ledger", "ledger", "pool", "pool", "network", "network", "router", "router", "importer", "importer", "observer", "metrics")),
		"consensus":   plugin("consensus/authority", map[string]any{"interval": "200ms"}, m("protocol", "protocol", "ledger", "ledger", "builder", "builder", "importer", "importer", "replication", "replication", "producer", "producer")),
		"api-query":   plugin("api/query", nil, m("protocol", "protocol", "ledger", "ledger", "pool", "pool")),
		"api-model":   plugin("api/http/account", nil, m("protocol", "protocol", "query", "api-query")),
		"api-ops":     plugin("api/http/ops", nil, map[string]any{"capabilities": "capability-snapshot", "ledger": "ledger", "pool": "pool", "network": "network", "height": "protocol", "metrics": "metrics", "storage": []string{"backend"}}),
		"api":         plugin("api/http", map[string]any{"listen": "127.0.0.1:0"}, map[string]any{"query": "api-query", "network": "network", "modules": []string{"api-model"}, "observer": "metrics"}),
		"node":        plugin("node/default", map[string]any{"shutdownTimeout": "5s"}, map[string]any{"ledger": "ledger", "host": "host", "consensus": "consensus", "resources": []string{"network", "router", "api"}, "workers": []string{"api", "voter"}}),
	}
	sources := []string{"ledger", "pool", "importer", "replication", "producer", "api"}
	p["capability-snapshot"] = plugin("node/capabilities", map[string]any{"names": sources}, map[string]any{"sources": sources})
	p["main"] = plugin("node/application", nil, map[string]any{"capabilities": "api-ops", "node": "node", "apis": []string{"api"}, "networks": []string{"network"}})
	return p
}
