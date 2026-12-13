package ops

import (
	"cmp"
	"encoding/json"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/core"
	"net/http"
	"slices"
)

// Capabilities is the same immutable consumer report used by startup and HTTP.
// The local inspector check is added here to avoid a snapshot->ops->snapshot
// dependency cycle. Checking it never calls Stats or Candidates.
func (r *Routes) Capabilities() []capability.Entry {
	entries := make([]capability.Entry, 0)
	if !capability.IsNil(r.d.Capabilities) {
		entries = append(entries, r.d.Capabilities.Capabilities()...)
	}
	_, ok := r.d.Pool.(core.MempoolInspector)
	e := capability.Check("pool", "MempoolInspector", ok, !capability.IsNil(r.d.Pool), "metrics fall back to candidates; deferred and byte counters unavailable")
	e.Component = "ops"
	entries = append(entries, e)
	slices.SortFunc(entries, func(a, b capability.Entry) int {
		if c := cmp.Compare(a.Component, b.Component); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Dependency, b.Dependency); c != 0 {
			return c
		}
		return cmp.Compare(a.Capability, b.Capability)
	})
	return entries
}
func (r *Routes) capabilities(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(r.Capabilities())
}
