package checks

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/nodeapi"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/workspace"
	"github.com/lengzhao/GoChainKit/shard"
)

// ModesReport is the result of `gochainkit-shard-test modes`: the deployment-mode
// checks of docs/sharding/2026-12-16-architecture.md §6 item 6 against a
// running network.
type ModesReport struct {
	Platform string       `json:"platform"`
	At       time.Time    `json:"at"`
	Shards   []ShardModes `json:"shards"`
	Locals   []LocalTrust `json:"locals"`
	CatchUp  *CatchUp     `json:"catchUp,omitempty"`
	Checks   []Check      `json:"checks"`
	Pass     bool         `json:"pass"`
}

// ShardModes compares one shard at one height across every node executing it.
type ShardModes struct {
	ID          uint64         `json:"id"`
	Height      uint64         `json:"height"`
	Block       string         `json:"block"`
	StateRoot   string         `json:"stateRoot"`
	Sources     []ModeSource   `json:"sources"`
	Producers   map[string]int `json:"producers"`   // blocks 1..Height by producer
	Placeholder int            `json:"placeholder"` // deterministic placeholder blocks (no producer, no signature)
}

// ModeSource is one node's view of the shard.
type ModeSource struct {
	Node      string `json:"node"`
	Mode      string `json:"mode"` // full (member), follower (full node of another shard), local
	API       string `json:"api"`
	Head      uint64 `json:"head"`
	Block     string `json:"block"`
	StateRoot string `json:"stateRoot"`
	Error     string `json:"error,omitempty"`
}

// LocalTrust is a local-verification node's trusted-check counters.
type LocalTrust struct {
	Node      string `json:"node"`
	Mode      string `json:"mode"`
	Confirmed uint64 `json:"confirmed"`
	Unknown   uint64 `json:"unknown"`
	Conflicts uint64 `json:"conflicts"`
}

// CatchUp measures how fast one full node re-executes every shard.
type CatchUp struct {
	Node    string       `json:"node"`
	Seconds float64      `json:"seconds"`
	Blocks  uint64       `json:"blocks"`
	Rate    float64      `json:"blocksPerSecond"`
	CPU     float64      `json:"avgCpuPercent"`
	Shards  []ShardCatch `json:"shards"`
}

type ShardCatch struct {
	ID      uint64  `json:"id"`
	From    uint64  `json:"from"` // height at the node's first API answer after restart
	Target  uint64  `json:"target"`
	Seconds float64 `json:"seconds"`
	Rate    float64 `json:"blocksPerSecond"`
}

type modes struct {
	c      nodeapi.Client
	mf     *shard.Manifest
	layout workspace.Layout
	rep    *ModesReport
}

func (d *modes) check(name string, pass bool, f string, a ...any) {
	c := Check{Name: name, Pass: pass, Detail: fmt.Sprintf(f, a...)}
	d.rep.Checks = append(d.rep.Checks, c)
	mark := "ok  "
	if !pass {
		mark = "FAIL"
	}
	fmt.Printf("%s %-30s %s\n", mark, name, c.Detail)
}

func runModes(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("modes", flag.ContinueOnError)
	layoutPath := f.String("network", "data/shardnet/network.json", "network.json from init")
	catchup := f.String("catchup", "", "member whose (freshly wiped and restarted) full node is timed until it reaches every shard's head")
	timeout := f.Duration("timeout", 10*time.Minute, "catch-up limit")
	wiped := f.Bool("wiped", false, "catch-up starts from genesis (databases removed); default: from the node's first answer")
	out := f.String("report", "", "write the JSON report here")
	if e := f.Parse(args); e != nil {
		return e
	}
	raw, e := os.ReadFile(*layoutPath)
	if e != nil {
		return e
	}
	d := &modes{c: nodeapi.Client{HTTP: &http.Client{Timeout: 5 * time.Second}}}
	if e = json.Unmarshal(raw, &d.layout); e != nil {
		return e
	}
	if d.mf, e = shard.Load(d.layout.Manifest); e != nil {
		return e
	}
	d.rep = &ModesReport{Platform: d.layout.PlatformID, At: time.Now(), Shards: []ShardModes{}, Locals: []LocalTrust{}}
	if *catchup != "" {
		if e := d.catchUp(ctx, *catchup, *timeout, *wiped); e != nil {
			return e
		}
	}
	for _, j := range d.mf.IDs() {
		d.compare(ctx, j)
	}
	d.trust(ctx)
	d.rep.Pass = !slices.ContainsFunc(d.rep.Checks, func(c Check) bool { return !c.Pass })
	if *out != "" {
		data, _ := json.MarshalIndent(d.rep, "", "  ")
		if e := os.WriteFile(*out, append(data, '\n'), 0o644); e != nil {
			return e
		}
	}
	if !d.rep.Pass {
		return fmt.Errorf("mode checks failed")
	}
	fmt.Println("PASS")
	return nil
}

// sources lists every node executing shard j: its members (full or local)
// and the full nodes of other shards following it.
func (d *modes) sources(j uint64) []ModeSource {
	var out []ModeSource
	for _, sl := range d.layout.Shards {
		for _, n := range sl.Nodes {
			if sl.ID == j {
				mode := n.Verify
				if mode == "" {
					mode = shard.VerifyFull
				}
				out = append(out, ModeSource{Node: n.Member, Mode: mode, API: n.API})
			}
			for _, f := range n.Follow {
				if f.Shard == j {
					out = append(out, ModeSource{Node: n.Member, Mode: "follower", API: f.API})
				}
			}
		}
	}
	return out
}

// at walks api's canonical chain from its head down to height.
func (d *modes) at(ctx context.Context, api string, height uint64) (nodeapi.Header, uint64, error) {
	h, _, e := d.c.Head(ctx, api)
	if e != nil {
		return nodeapi.Header{}, 0, e
	}
	top := h.Height
	for h.Height > height {
		if h, e = d.c.Block(ctx, api, h.Parent); e != nil {
			return nodeapi.Header{}, top, e
		}
	}
	if h.Height != height {
		return nodeapi.Header{}, top, fmt.Errorf("head %d below %d", top, height)
	}
	return h, top, nil
}

func (d *modes) compare(ctx context.Context, j uint64) {
	srcs := d.sources(j)
	height := uint64(0)
	for i, s := range srcs {
		h, _, e := d.c.Head(ctx, s.API)
		if e != nil {
			srcs[i].Error = e.Error()
			continue
		}
		if height == 0 || h.Height < height {
			height = h.Height
		}
	}
	if height > 1 {
		height-- // leave room for a block in flight
	}
	sm := ShardModes{ID: j, Height: height, Producers: map[string]int{}}
	modesSeen := map[string]bool{}
	agree, reached := 0, 0
	for i := range srcs {
		s := &srcs[i]
		if s.Error != "" {
			continue
		}
		h, top, e := d.at(ctx, s.API, height)
		s.Head = top
		if e != nil {
			s.Error = e.Error()
			continue
		}
		reached++
		s.Block, s.StateRoot = h.ID, h.StateRoot
		if sm.Block == "" {
			sm.Block, sm.StateRoot = h.ID, h.StateRoot
		}
		if h.ID == sm.Block && h.StateRoot == sm.StateRoot {
			agree++
			modesSeen[s.Mode] = true
		}
	}
	sm.Sources = srcs
	d.check(fmt.Sprintf("shard %d state root", j), reached == len(srcs) && agree == reached && height > 0,
		"height %d root %.16s: %d/%d nodes agree (modes %v)", height, sm.StateRoot, agree, len(srcs), keys(modesSeen))
	if len(d.mf.Shards) > 1 && d.hasLocal(j) {
		d.check(fmt.Sprintf("shard %d both modes", j), modesSeen["local"] && (modesSeen["full"] || modesSeen["follower"]), "local and full nodes reach the same state")
	}
	// Signing: every block of shard j is sealed by a member of shard j; full
	// nodes of other shards never sign it.
	members := map[string]bool{}
	for i := range d.mf.Shards[j-1].Members {
		members[string(binary.BigEndian.AppendUint16(nil, uint16(i)))] = true
	}
	api := ""
	for _, s := range srcs {
		if s.Error == "" && s.Mode == "follower" {
			api = s.API
			break
		}
	}
	if api == "" && len(srcs) > 0 {
		api = srcs[0].API
	}
	bad := 0
	h, _, e := d.at(ctx, api, height)
	for e == nil && h.Height > 0 {
		if members[h.Producer] {
			sm.Producers[d.mf.Shards[j-1].Members[binary.BigEndian.Uint16([]byte(h.Producer))].ID]++
		}
		if h.Placeholder {
			sm.Placeholder++
		}
		if signerProblem(h, members) != "" {
			bad++
		}
		h, e = d.c.Block(ctx, api, h.Parent)
	}
	// Over the API this checks the authorized list and the presence of a
	// proof; `audit` verifies the proofs offline.
	d.check(fmt.Sprintf("shard %d signers", j), e == nil && bad == 0, "%d blocks, producers %v, unsigned placeholders %d, unlisted or unproven %d (%v)", height, sm.Producers, sm.Placeholder, bad, e)
	d.rep.Shards = append(d.rep.Shards, sm)
}

// signerProblem judges one header against its shard's authorized members: an
// placeholder block (every node derives it) must carry no proof; any other block
// must name an authorized producer and carry a proof.
func signerProblem(h nodeapi.Header, members map[string]bool) string {
	switch {
	case h.Placeholder && h.Signed:
		return "placeholder block carries a proof"
	case h.Placeholder:
		return ""
	case !members[h.Producer]:
		return fmt.Sprintf("producer %q not authorized", h.Producer)
	case !h.Signed:
		return "normal block without proof"
	}
	return ""
}

func (d *modes) hasLocal(j uint64) bool {
	for _, n := range d.layout.Shards[j-1].Nodes {
		if n.Verify == shard.VerifyLocal {
			return true
		}
	}
	return false
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// trust reads /v1/neighbor/status of every member.
func (d *modes) trust(ctx context.Context) {
	if len(d.mf.Shards) < 2 {
		return
	}
	for _, sl := range d.layout.Shards {
		for _, n := range sl.Nodes {
			var st struct {
				Mode  string `json:"mode"`
				Trust struct {
					Confirmed, Unknown, Conflicts uint64
				} `json:"trust"`
			}
			if e := d.c.Get(ctx, n.API+"/v1/neighbor/status", &st); e != nil {
				d.check("status "+n.Member, false, "%v", e)
				continue
			}
			want := n.Verify
			if want == "" {
				want = shard.VerifyFull
			}
			if st.Mode != want {
				d.check("mode "+n.Member, false, "reports %q, configured %q", st.Mode, want)
			}
			if st.Mode == shard.VerifyLocal {
				d.rep.Locals = append(d.rep.Locals, LocalTrust{Node: n.Member, Mode: st.Mode, Confirmed: st.Trust.Confirmed, Unknown: st.Trust.Unknown, Conflicts: st.Trust.Conflicts})
				d.check("trusted checks "+n.Member, st.Trust.Confirmed > 0 && st.Trust.Conflicts == 0, "confirmed %d, unknown %d, conflicts %d", st.Trust.Confirmed, st.Trust.Unknown, st.Trust.Conflicts)
			}
		}
	}
}

// catchUp times member's full node (just restarted on empty databases) until
// it holds every shard up to the head the network had when timing started.
func (d *modes) catchUp(ctx context.Context, member string, limit time.Duration, wiped bool) error {
	var node *workspace.NodeLayout
	for s := range d.layout.Shards {
		for i := range d.layout.Shards[s].Nodes {
			if d.layout.Shards[s].Nodes[i].Member == member {
				node = &d.layout.Shards[s].Nodes[i]
			}
		}
	}
	if node == nil || len(node.Follow) == 0 {
		return fmt.Errorf("catchup: %s is not a full node of this network", member)
	}
	apis := map[uint64]string{}
	own, _ := strconv.ParseUint(strings.TrimPrefix(strings.Split(member, "-")[0], "s"), 10, 64)
	apis[own] = node.API
	for _, f := range node.Follow {
		apis[f.Shard] = f.API
	}
	cu := &CatchUp{Node: member}
	targets := map[uint64]uint64{}
	for j := range apis {
		for _, s := range d.sources(j) {
			if s.Node == member {
				continue
			}
			if h, _, e := d.c.Head(ctx, s.API); e == nil && h.Height > targets[j] {
				targets[j] = h.Height
			}
		}
	}
	pid := 0
	if raw, e := os.ReadFile(filepath.Join(node.Directory, "node.pid")); e == nil {
		pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	start := time.Now()
	done := map[uint64]float64{}
	from := map[uint64]uint64{}
	var cpu []float64
	for len(done) < len(apis) {
		if time.Since(start) > limit {
			return fmt.Errorf("catchup: %s did not reach %v within %s (done %v)", member, targets, limit, done)
		}
		for j, api := range apis {
			if _, ok := done[j]; ok {
				continue
			}
			h, _, e := d.c.Head(ctx, api)
			if e != nil {
				continue
			}
			if _, ok := from[j]; !ok && !wiped {
				from[j] = min(h.Height, targets[j])
			}
			if h.Height >= targets[j] {
				done[j] = time.Since(start).Seconds()
			}
		}
		if pid > 0 {
			if o, e := exec.CommandContext(ctx, "ps", "-o", "%cpu=", "-p", strconv.Itoa(pid)).Output(); e == nil {
				if v, e := strconv.ParseFloat(strings.TrimSpace(string(o)), 64); e == nil {
					cpu = append(cpu, v)
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	for _, j := range d.mf.IDs() {
		sec := done[j]
		n := targets[j] - from[j]
		cu.Shards = append(cu.Shards, ShardCatch{ID: j, From: from[j], Target: targets[j], Seconds: sec, Rate: float64(n) / max(sec, 0.001)})
		cu.Blocks += n
		cu.Seconds = max(cu.Seconds, sec)
	}
	cu.Rate = float64(cu.Blocks) / max(cu.Seconds, 0.001)
	for _, v := range cpu {
		cu.CPU += v / float64(len(cpu))
	}
	d.rep.CatchUp = cu
	d.check("catch-up "+member, true, "%d missing blocks of %d shards in %.1fs (%.1f blocks/s, avg CPU %.0f%%)", cu.Blocks, len(apis), cu.Seconds, cu.Rate, cu.CPU)
	return nil
}
