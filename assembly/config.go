// Package assembly loads the flat application graph and delegates the complete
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
	Root    string
	Plugins map[string]any
}

func Load(ctx context.Context, reader io.Reader) (core.Node, *build.Result, error) {
	cfg, err := Decode(reader)
	if err != nil {
		return nil, nil, err
	}
	return build.Build[core.Node](ctx, cfg.Plugins, cfg.Root)
}

// Decode accepts a flat PluginKit graph (Load executes main; maintenance may
// build an individual instance without a main). CLI execution and
// programmatic loading use this strict parser and the same size limit.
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
	if len(graph) == 0 {
		return Config{}, fmt.Errorf("plugin graph required")
	}
	for id, entry := range graph {
		if _, ok := entry.(map[string]any); !ok {
			return Config{}, fmt.Errorf("plugin %q must be an object", id)
		}
	}
	return Config{Root: "main", Plugins: graph}, nil
}
