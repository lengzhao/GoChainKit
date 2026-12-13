// Package capabilities snapshots consumer-owned reports for startup and ops.
package capabilities

import (
	"cmp"
	"fmt"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/pluginkit"
	"slices"
)

type Config struct {
	Names []string `json:"names"`
}
type Deps struct {
	Sources []capability.Reporter `json:"sources,omitempty"`
}
type Snapshot struct{ entries []capability.Entry }

func init() { pluginkit.Register("node/capabilities", New) }
func New(c Config, d Deps) (*Snapshot, error) {
	if len(c.Names) != len(d.Sources) {
		return nil, fmt.Errorf("capabilities: one component name per source required")
	}
	entries := make([]capability.Entry, 0)
	seen := map[string]bool{}
	for i, s := range d.Sources {
		name := c.Names[i]
		if name == "" || seen[name] || capability.IsNil(s) {
			return nil, fmt.Errorf("capabilities: unique names and nonnil sources required")
		}
		seen[name] = true
		for _, e := range s.Capabilities() {
			e.Component = name
			entries = append(entries, e)
		}
	}
	slices.SortFunc(entries, func(a, b capability.Entry) int {
		if v := cmp.Compare(a.Component, b.Component); v != 0 {
			return v
		}
		if v := cmp.Compare(a.Dependency, b.Dependency); v != 0 {
			return v
		}
		return cmp.Compare(a.Capability, b.Capability)
	})
	return &Snapshot{entries}, nil
}
func (s *Snapshot) Capabilities() []capability.Entry {
	return append([]capability.Entry{}, s.entries...)
}
