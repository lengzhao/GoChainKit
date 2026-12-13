// Package scheme names the state-commitment schemes a protocol can bind into
// its identity. The scheme is a chain rule: it changes state roots, so it is
// part of the protocol version or genesis binding, never a runtime toggle.
package scheme

import (
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/statetree"
)

type Scheme uint8

const (
	// Flat hashes the full sorted state: O(state) per commitment. Default,
	// and the only scheme of chains created before state-tree/v1 existed.
	Flat Scheme = 1
	// Tree commits to the statetree root (sha256, domain
	// "gochainkit/statetree/v1"): O(changes × depth) per commitment.
	Tree Scheme = 2
)

const (
	FlatName = "flat/v1"
	TreeName = "state-tree/v1"
)

// Parse maps a configuration value to a scheme; empty selects Flat.
func Parse(name string) (Scheme, error) {
	switch name {
	case "", FlatName:
		return Flat, nil
	case TreeName:
		return Tree, nil
	}
	return 0, fmt.Errorf("unknown state commitment %q (want %q or %q)", name, FlatName, TreeName)
}

func (s Scheme) String() string {
	if s == Tree {
		return TreeName
	}
	return FlatName
}

// TreeRoot computes a Tree-scheme commitment.
func TreeRoot(ctx context.Context, base core.StateReader, writes map[string][]byte, deletes []string) ([32]byte, error) {
	id, err := statetree.Commit(ctx, base, writes, deletes)
	return [32]byte(id), err
}
