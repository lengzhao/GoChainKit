package node

import (
	"context"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/startup"
	"github.com/lengzhao/GoChainKit/core"
)

// GroupDeps lists the nodes one process runs side by side, e.g. every shard
// of a full-verification node (docs/sharding/2026-12-16-architecture.md §1).
type GroupDeps struct {
	Nodes []core.Node `json:"nodes"`
}

type group struct{ nodes []core.Node }

// NewGroup runs nodes concurrently; the first one to stop stops the rest.
func NewGroup(_ struct{}, d GroupDeps) (core.Node, error) {
	if len(d.Nodes) == 0 {
		return nil, fmt.Errorf("node group: nodes required")
	}
	for _, n := range d.Nodes {
		if capability.IsNil(n) {
			return nil, fmt.Errorf("node group: nil node")
		}
	}
	return &group{d.Nodes}, nil
}

func (g *group) Run(ctx context.Context) (out error) {
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	count := 0
	for _, n := range g.nodes {
		if _, ok := n.(*runner); ok {
			count++
		}
	}
	if count > 0 {
		run = startup.WithGroup(run, count)
	}
	results := make(chan error, len(g.nodes))
	for _, n := range g.nodes {
		go func(n core.Node) { results <- n.Run(run) }(n)
	}
	for range g.nodes {
		e := <-results
		if run.Err() == nil {
			if e == nil {
				e = fmt.Errorf("node group: a node stopped unexpectedly")
			}
			cancel()
			out = errors.Join(out, e)
			continue
		}
		if e != nil && !pureCancellation(e) {
			out = errors.Join(out, e)
		}
	}
	return out
}
