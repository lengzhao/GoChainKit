// Package devnet manages persistent development network manifests.
package devnet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/lengzhao/pluginkit/build"
)

// Profile owns the network-specific configuration and identity material.
// Verify must never create or replace missing keys.
type Profile struct {
	Network   string
	Nodes     int
	Preflight func(context.Context) error
	Create    func(context.Context, string) (peerID, address string, err error)
	Verify    func(context.Context, string, Node) error
	Render    func(Config, Manifest, Node) ([]byte, error)
}

func resolve(ctx context.Context, name string) (*Profile, error) {
	if name == "" {
		return nil, fmt.Errorf("devnet profile required")
	}
	graph := map[string]any{"profile": map[string]any{"use": "node/devnet/" + name}}
	p, _, err := build.Build[*Profile](ctx, graph, "profile")
	if err != nil {
		return nil, fmt.Errorf("devnet profile %q: %w", name, err)
	}
	if p == nil || p.Network == "" || p.Nodes < 1 || p.Preflight == nil || p.Create == nil || p.Verify == nil || p.Render == nil {
		return nil, fmt.Errorf("incomplete devnet profile %q", name)
	}
	return p, nil
}

type Config struct {
	Profile             string
	Directory, DataRoot string
	APIListen           string
	GenesisTime         int64
}
type Node struct {
	Name       string `json:"name"`
	PeerID     string `json:"peerId"`
	Address    string `json:"address"`
	Config     string `json:"config"`
	ConfigHash string `json:"configHash"`
}
type Manifest struct {
	Profile     string `json:"profile"`
	Version     int    `json:"version"`
	Network     string `json:"network"`
	GenesisTime int64  `json:"genesisTime"`
	Nodes       []Node `json:"nodes"`
}

func emptyDirectory(path string) error {
	if info, err := os.Lstat(path); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("not a real directory: %s", path)
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("partial/existing initialization at %s; inspect it before using a new directory", path)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.MkdirAll(path, 0700)
}
func writeExclusive(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	return errors.Join(writeErr, syncErr, file.Close())
}

// Initialize creates once, or verifies an existing manifest and its keys/configs.
// Failure preserves partial state for inspection. It never replaces material.
func Initialize(ctx context.Context, c Config) (Manifest, error) {
	var out Manifest
	if c.Directory == "" || c.DataRoot == "" {
		return out, fmt.Errorf("directory and data root required")
	}
	var err error
	c.Directory, err = filepath.Abs(c.Directory)
	if err != nil {
		return out, err
	}
	c.DataRoot, err = filepath.Abs(c.DataRoot)
	if err != nil {
		return out, err
	}
	profile, err := resolve(ctx, c.Profile)
	if err != nil {
		return out, err
	}
	if err := profile.Preflight(ctx); err != nil {
		return out, err
	}
	path := filepath.Join(c.Directory, "manifest.json")
	if data, err := os.ReadFile(path); err == nil {
		if err = json.Unmarshal(data, &out); err != nil {
			return out, err
		}
		if out.Version != 1 || out.Profile != c.Profile || out.Network != profile.Network || len(out.Nodes) != profile.Nodes {
			return out, fmt.Errorf("incompatible devnet manifest")
		}
		for i, node := range out.Nodes {
			name := fmt.Sprintf("node%d", i+1)
			if node.Name != name || node.Config != filepath.Join(c.Directory, name+".yaml") {
				return out, fmt.Errorf("invalid manifest paths")
			}
			data, err := os.ReadFile(node.Config)
			if err != nil {
				return out, err
			}
			hash := sha256.Sum256(data)
			if node.ConfigHash != hex.EncodeToString(hash[:]) {
				return out, fmt.Errorf("configuration modified: %s", node.Config)
			}
			if err := profile.Verify(ctx, filepath.Join(c.DataRoot, name), node); err != nil {
				return out, err
			}
		}
		return out, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return out, err
	}
	if err = emptyDirectory(c.Directory); err != nil {
		return out, err
	}
	if err = writeExclusive(filepath.Join(c.Directory, "initializing"), []byte("Initialization incomplete until manifest.json exists.\n")); err != nil {
		return out, err
	}
	if c.GenesisTime == 0 {
		c.GenesisTime = time.Now().Unix() - 1
	}
	if c.GenesisTime < 1 {
		return out, fmt.Errorf("positive genesis time required")
	}
	out = Manifest{Version: 1, Profile: c.Profile, Network: profile.Network, GenesisTime: c.GenesisTime}
	for i := 1; i <= profile.Nodes; i++ {
		name := fmt.Sprintf("node%d", i)
		if err = emptyDirectory(filepath.Join(c.DataRoot, name)); err != nil {
			return out, err
		}
		id, address, err := profile.Create(ctx, filepath.Join(c.DataRoot, name))
		if err != nil {
			return out, err
		}
		out.Nodes = append(out.Nodes, Node{Name: name, PeerID: id, Address: address, Config: filepath.Join(c.Directory, name+".yaml")})
	}
	for i, node := range out.Nodes {
		data, err := profile.Render(c, out, node)
		if err != nil {
			return out, err
		}
		if err = writeExclusive(node.Config, data); err != nil {
			return out, err
		}
		hash := sha256.Sum256(data)
		out.Nodes[i].ConfigHash = hex.EncodeToString(hash[:])
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return out, err
	}
	if err = writeExclusive(path, data); err != nil {
		return out, err
	}
	return out, nil
}
