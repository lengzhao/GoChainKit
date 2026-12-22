package platform

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/nodeapi"
	"github.com/lengzhao/GoChainKit/shard"
)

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
	regs, e := nodeapi.FetchRegistry(ctx, &http.Client{Timeout: 10 * time.Second}, *root)
	if e != nil {
		return e
	}
	v, err := nodeapi.FetchTopology(ctx, &http.Client{Timeout: 10 * time.Second}, *root)
	if err != nil {
		return err
	}
	if v.Platform != shard.PlatformHex(mf) {
		return fmt.Errorf("root platform mismatch")
	}
	for i, r := range regs {
		for _, s := range v.Shards {
			if r.ID == s.ID && r.Activation == s.Activation && !s.Pending {
				regs[i].ParentBlock = s.ParentBlock
				break
			}
		}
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
