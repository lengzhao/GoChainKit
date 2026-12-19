// Package utxopow provides the three-node PoW currency development network.
package utxopow

import (
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	secret "github.com/lengzhao/GoChainKit/keystore/secret"
	identity "github.com/lengzhao/GoChainKit/network/identity"
	"github.com/lengzhao/GoChainKit/node/devnet"
	pow "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	"github.com/lengzhao/pluginkit"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"gopkg.in/yaml.v3"
)

//go:embed template.yaml
var template []byte

const Network = "gochainkit-devnet-v1"

const Name = "utxo-pow"

func init() {
	pluginkit.Register("node/devnet/"+Name, func() (*devnet.Profile, error) {
		return &devnet.Profile{Network: Network, Nodes: 3, Preflight: preflight, Create: create, Verify: verify, Render: configuration}, nil
	})
}

func preflight(ctx context.Context) error {
	password, err := secret.Default().Secret(ctx)
	clear(password)
	return err
}
func nodeStore(dir string) (*keystore.EncryptedFile, error) {
	return keystore.NewEncryptedFile(keystore.FileConfig{Directory: filepath.Join(dir, "keys")}, secret.Default())
}
func peerID(raw []byte) (string, error) {
	key, err := crypto.UnmarshalPrivateKey(raw)
	clear(raw)
	if err != nil {
		return "", err
	}
	id, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return "", err
	}
	return id.String(), nil
}
func verify(ctx context.Context, dir string, node devnet.Node) error {
	store, err := nodeStore(dir)
	if err != nil {
		return err
	}
	key, err := suite.Load(ctx, store, "wallet")
	if err != nil {
		return err
	}
	address := asset.AddressOf(key[32:])
	clear(key)
	if hex.EncodeToString(address[:]) != node.Address {
		return fmt.Errorf("wallet does not match manifest")
	}
	raw, err := store.Get(ctx, "p2p")
	if err != nil {
		return err
	}
	id, err := peerID(raw)
	if err != nil {
		return err
	}
	if id != node.PeerID {
		return fmt.Errorf("P2P identity does not match manifest")
	}
	return nil
}
func create(ctx context.Context, dir string) (string, string, error) {
	store, err := nodeStore(dir)
	if err != nil {
		return "", "", err
	}
	address, err := suite.CreateAddress(ctx, store, "wallet")
	if err != nil {
		return "", "", err
	}
	provider, err := identity.New(identity.Config{KeyID: "p2p"}, identity.Deps{Store: store})
	if err != nil {
		return "", "", err
	}
	raw, err := provider.PrivateKey(ctx)
	if err != nil {
		return "", "", err
	}
	id, err := peerID(raw)
	return id, hex.EncodeToString(address[:]), err
}
func configuration(c devnet.Config, m devnet.Manifest, node devnet.Node) ([]byte, error) {
	var graph map[string]any
	if err := yaml.Unmarshal(template, &graph); err != nil {
		return nil, err
	}
	plugins := graph
	config := func(id string, value any) { plugins[id].(map[string]any)["config"] = value }
	data := filepath.Join(c.DataRoot, node.Name)
	config("model", map[string]any{"coinbaseMaturity": 5})
	config("rule", pow.Config{InitialBits: 0x207fffff, LimitBits: 0x207fffff, RetargetInterval: 20, TargetSpacing: 2, MedianWindow: 11, FutureDrift: 7200, InitialReward: assetcap.Units(5000000000), HalvingInterval: 150, Currency: true})
	config("protocol", map[string]any{"network": Network, "genesisTime": m.GenesisTime, "producer": node.Address, "stateCommitment": "state-tree/v1"})
	config("backend", map[string]any{"path": filepath.Join(data, "chain.db")})
	config("keys", map[string]any{"directory": filepath.Join(data, "keys")})
	seeds := []string{}
	for _, other := range m.Nodes {
		if other.Name != node.Name {
			seeds = append(seeds, "/dns4/"+other.Name+"/tcp/19001/p2p/"+other.PeerID)
		}
	}
	config("network", map[string]any{"listen": []string{"/ip4/0.0.0.0/tcp/19001"}, "seeds": seeds})
	config("replication", map[string]any{"interval": "200ms"})
	// Different schedules reduce constant same-height races while keeping every
	// node an independent miner. They are local settings, not consensus inputs.
	intervals := map[string]string{"node1": "2s", "node2": "3100ms", "node3": "4300ms"}
	config("consensus", map[string]any{"interval": intervals[node.Name]})
	listen := c.APIListen
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	config("api", map[string]any{"listen": listen})
	// PluginKit consumes JSON field names. Normalize typed configs through JSON
	// before YAML encoding, including omitting nonserializable clock callbacks.
	raw, err := json.Marshal(graph)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	if err = json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	return yaml.Marshal(normalized)
}
