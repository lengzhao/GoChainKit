package devnet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lengzhao/pluginkit"
)

func init() {
	pluginkit.Register("node/devnet/test-single", func() (*Profile, error) {
		return &Profile{Network: "single", Nodes: 1,
			Preflight: func(context.Context) error { return nil },
			Create: func(_ context.Context, dir string) (string, string, error) {
				return "peer", "owner", writeExclusive(filepath.Join(dir, "identity"), []byte("peer"))
			},
			Verify: func(_ context.Context, dir string, node Node) error {
				id, err := os.ReadFile(filepath.Join(dir, "identity"))
				if err != nil {
					return err
				}
				if string(id) != node.PeerID {
					return errors.New("identity mismatch")
				}
				return nil
			},
			Render: func(_ Config, m Manifest, n Node) ([]byte, error) { return []byte(m.Network + "/" + n.Name), nil },
		}, nil
	})
}

func TestProfileControlsCreationAndReopen(t *testing.T) {
	root := t.TempDir()
	cfg := Config{Directory: filepath.Join(root, "network"), DataRoot: filepath.Join(root, "data"), GenesisTime: 42}
	for _, name := range []string{"", "missing"} {
		cfg.Profile = name
		if _, err := Initialize(t.Context(), cfg); err == nil {
			t.Fatalf("accepted %q", name)
		}
		if _, err := os.Stat(cfg.Directory); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid profile touched network directory: %v", err)
		}
	}
	cfg.Profile = "test-single"
	m, err := Initialize(t.Context(), cfg)
	if err != nil || m.Profile != cfg.Profile || len(m.Nodes) != 1 || m.Nodes[0].PeerID != "peer" {
		t.Fatal(m, err)
	}
	if _, err := Initialize(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.DataRoot, "node1", "identity"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Initialize(t.Context(), cfg); err == nil {
		t.Fatal("reopened with another identity")
	}
}
