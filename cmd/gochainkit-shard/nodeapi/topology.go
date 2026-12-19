package nodeapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/shard"
)

// FetchRegistry reads the registrations from a root member's API.
func FetchRegistry(ctx context.Context, c *http.Client, root string) ([]shardcap.Registration, error) {
	req, e := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(root, "/")+"/v1/shards/registry", nil)
	if e != nil {
		return nil, e
	}
	rep, e := c.Do(req)
	if e != nil {
		return nil, e
	}
	defer rep.Body.Close()
	body, e := io.ReadAll(io.LimitReader(rep.Body, 64<<20))
	if e != nil {
		return nil, e
	}
	if rep.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: registry %d: %s", root, rep.StatusCode, body)
	}
	var out struct {
		Shards []shardcap.Registration `json:"shards"`
	}
	if e = json.Unmarshal(body, &out); e != nil {
		return nil, e
	}
	return out.Shards, nil
}

// runRegistry writes the manifest grown by the root's registrations: members
// of every shard restart with it before the new shards' activation slots.
// FetchTopology reads a node's adopted topology (GET /v1/shards/topology).
func FetchTopology(ctx context.Context, c *http.Client, api string) (shard.TopologyView, error) {
	var v shard.TopologyView
	req, e := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(api, "/")+"/v1/shards/topology", nil)
	if e != nil {
		return v, e
	}
	rep, e := c.Do(req)
	if e != nil {
		return v, e
	}
	defer rep.Body.Close()
	body, e := io.ReadAll(io.LimitReader(rep.Body, 8<<20))
	if e != nil {
		return v, e
	}
	if rep.StatusCode != http.StatusOK {
		return v, fmt.Errorf("%s: topology %d: %s", api, rep.StatusCode, body)
	}
	return v, json.Unmarshal(body, &v)
}
