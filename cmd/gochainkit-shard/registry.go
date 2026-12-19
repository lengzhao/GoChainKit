package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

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
func runRegistry(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("registry", flag.ContinueOnError)
	path := f.String("manifest", "data/shardnet/platform.yaml", "current platform manifest")
	root := f.String("root", "", "API URL of a root shard member")
	out := f.String("out", "", "write the grown manifest here (default: print)")
	if e := f.Parse(args); e != nil {
		return e
	}
	mf, e := shard.Load(*path)
	if e != nil {
		return e
	}
	if *root == "" {
		return fmt.Errorf("--root required")
	}
	regs, e := FetchRegistry(ctx, &http.Client{Timeout: 10 * time.Second}, *root)
	if e != nil {
		return e
	}
	grown, e := shard.Adopt(mf, regs)
	if e != nil {
		return e
	}
	data, e := grown.Marshal()
	if e != nil {
		return e
	}
	if *out == "" {
		_, e = os.Stdout.Write(data)
		return e
	}
	fmt.Printf("platform %s: %d shard(s) %v, %d registered\n", shard.PlatformHex(grown), len(grown.Shards), grown.IDs(), len(regs))
	return os.WriteFile(*out, data, 0o644)
}
