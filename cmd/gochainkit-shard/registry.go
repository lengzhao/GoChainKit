package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/shard"
)

// Adopt adds the root management contract's registrations to mf (dynamic
// topology, 2026-12-16-architecture.md §4). It is idempotent; existing shards
// and their identities are unchanged.
func Adopt(mf *shard.Manifest, regs []account.Registration) (*shard.Manifest, error) {
	out := mf
	for _, r := range regs {
		s := shard.Shard{ID: r.ID, Activation: r.Activation}
		for _, m := range r.Members {
			s.Members = append(s.Members, shard.Member{ID: m.ID, Key: shard.Key{Algorithm: shard.KeyAlgorithm, Bytes: m.Key}})
		}
		var e error
		if out, e = out.Register(s); e != nil {
			return nil, e
		}
	}
	// Every registered shard must come from the root: a scheduled shard the
	// registry does not list would be a local invention.
	listed := map[uint64]bool{}
	for _, r := range regs {
		listed[r.ID] = true
	}
	for _, s := range out.Shards {
		if !s.Initial() && !listed[s.ID] {
			return nil, fmt.Errorf("shard %d is not registered on the root", s.ID)
		}
	}
	return out, nil
}

// FetchRegistry reads the registrations from a root member's API.
func FetchRegistry(ctx context.Context, c *http.Client, root string) ([]account.Registration, error) {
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
		Shards []account.Registration `json:"shards"`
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
	grown, e := Adopt(mf, regs)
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
	fmt.Printf("platform %s: %d shard(s) %v, %d registered\n", hexID(grown), len(grown.Shards), grown.IDs(), len(regs))
	return os.WriteFile(*out, data, 0o644)
}
