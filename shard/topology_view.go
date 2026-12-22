package shard

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"time"

	httpcap "github.com/lengzhao/GoChainKit/cap/http"
)

// TopologyShard is one shard of GET /v1/shards/topology.
type TopologyShard struct {
	ID          uint64 `json:"id"`
	Activation  uint64 `json:"activation"`
	Genesis     string `json:"genesis,omitempty"`
	ParentBlock []byte `json:"parentBlock,omitempty"`
	Pending     bool   `json:"pending,omitempty"`
	Initial     bool   `json:"initial"`
	// Registered is the root slot of the registering block (created shards).
	Registered *uint64 `json:"registered,omitempty"`
	// ActiveAtFinal is evaluated at the published finalized root slot.
	ActiveAtFinal bool       `json:"activeAtFinal"`
	Runtime       string     `json:"runtime"`
	RetryAt       *time.Time `json:"retryAt,omitempty"`
	// API is where this node serves the shard; empty while it does not.
	API   string `json:"api,omitempty"`
	Error string `json:"error,omitempty"`
}

// TopologyView is the node's adopted topology (GET /v1/shards/topology).
type TopologyView struct {
	Version   uint64          `json:"version"`
	Platform  string          `json:"platform"`
	RootFinal uint64          `json:"rootFinal"`
	Horizon   uint64          `json:"horizon"`
	Shards    []TopologyShard `json:"shards"`
}

// View reports the adopted topology and where this node serves each shard.
func (x *Expander) View() TopologyView {
	cp := x.d.Topology.Checkpoint()
	mf, regs, table := cp.Manifest, cp.Registrations, cp.Snapshot.Copy()
	slots := make(map[uint64]uint64, len(regs))
	for _, r := range regs {
		slots[r.ID] = r.Slot
	}
	x.children.mu.Lock()
	defer x.children.mu.Unlock()
	out := TopologyView{Platform: PlatformHex(mf), Version: cp.Version, RootFinal: cp.RootFinal, Horizon: cp.Horizon, Shards: []TopologyShard{}}
	for _, s := range mf.Shards {
		ts := TopologyShard{ParentBlock: slices.Clone(s.ParentBlock), ID: s.ID, Activation: s.Activation, Genesis: hex.EncodeToString([]byte(table[s.ID].Genesis)), Initial: s.Initial()}
		if slot, ok := slots[s.ID]; ok {
			ts.Registered = &slot
		}
		ts.ActiveAtFinal = (ts.Initial || ts.Registered != nil) && s.Activation <= cp.RootFinal && s.Activation <= cp.Horizon
		ts.Runtime = "waiting"
		if api, ok := x.cfg.Endpoints[strconv.FormatUint(s.ID, 10)]; ok {
			ts.Runtime, ts.API = "configured", api
		} else if n := x.children.running[s.ID]; n != nil {
			switch {
			case n.err != nil && n.retry.IsZero():
				ts.Runtime, ts.Error = "stopped", n.err.Error()
			case n.err != nil:
				retry := n.retry
				ts.Runtime, ts.Error, ts.RetryAt = "retrying", n.err.Error(), &retry
			case n.api != "":
				ts.Runtime, ts.API = "ready", n.api
			default:
				select {
				case <-n.stopped:
					ts.Runtime = "stopped"
				default:
					ts.Runtime = "starting"
				}
			}
		}
		out.Shards = append(out.Shards, ts)
	}
	for _, r := range regs {
		if !mf.Has(r.ID) {
			slot := r.Slot
			out.Shards = append(out.Shards, TopologyShard{ID: r.ID, Activation: r.Activation, Registered: &slot, Pending: true, Runtime: "waiting"})
		}
	}
	slices.SortFunc(out.Shards, func(a, b TopologyShard) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

func (x *Expander) Routes() []httpcap.Route {
	return []httpcap.Route{{Pattern: "GET /v1/shards/topology", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(x.View())
	})}}
}

var _ httpcap.RouteProvider = (*Expander)(nil)
