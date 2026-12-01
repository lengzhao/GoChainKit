// Package assembly loads the application envelope and delegates the complete
// dependency graph to PluginKit; it owns no parallel plugin registry.
package assembly

import (
	"context"
	"fmt"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit/app/configio"
	"github.com/lengzhao/pluginkit/build"
	"io"
)

const MaxConfigBytes = 1 << 20

type Config struct {
	Root    string         `yaml:"root"`
	Plugins map[string]any `yaml:"plugins"`
}

func Load(ctx context.Context, reader io.Reader) (core.Node, *build.Result, error) {
	cfg, err := Decode(reader)
	if err != nil {
		return nil, nil, err
	}
	return build.Build[core.Node](ctx, cfg.Plugins, cfg.Root)
}

// Decode accepts a flat PluginKit graph rooted at main, or the legacy
// root/plugins envelope. Both CLI execution and programmatic loading use this
// strict parser and the same size limit.
func Decode(reader io.Reader) (Config, error) {
	data, err := io.ReadAll(io.LimitReader(reader, MaxConfigBytes+1))
	if err != nil {
		return Config{}, err
	}
	if len(data) > MaxConfigBytes {
		return Config{}, fmt.Errorf("configuration exceeds size limit")
	}
	graph, err := configio.Decode(configio.Document{Data: data})
	if err != nil {
		return Config{}, err
	}
	if root, legacy := graph["root"].(string); legacy {
		plugins, ok := graph["plugins"].(map[string]any)
		if len(graph) != 2 || root == "" || !ok || len(plugins) == 0 {
			return Config{}, fmt.Errorf("legacy configuration requires only root and nonempty plugins")
		}
		return Config{Root: root, Plugins: plugins}, nil
	}
	if len(graph) == 0 {
		return Config{}, fmt.Errorf("plugin graph required")
	}
	return Config{Root: "main", Plugins: graph}, nil
}
