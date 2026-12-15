package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/shard"
)

type header struct {
	ID        string
	Height    uint64
	Parent    string
	Timestamp int64
	Producer  string
	StateRoot string
}

func decodeHeader(id string, data []byte) (header, error) {
	var env composed.Envelope
	if e := json.Unmarshal(data, &env); e != nil {
		return header{}, e
	}
	h := env.Header
	return header{ID: id, Height: h.Height, Parent: hex.EncodeToString(h.Parent), Timestamp: h.Timestamp, Producer: string(h.Producer), StateRoot: hex.EncodeToString(h.StateRoot)}, nil
}

type client struct{ http *http.Client }

func (c client) get(ctx context.Context, url string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, "GET", url, nil)
	if e != nil {
		return e
	}
	r, e := c.http.Do(req)
	if e != nil {
		return e
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 512))
		return fmt.Errorf("GET %s: %d %s", url, r.StatusCode, b)
	}
	return json.NewDecoder(r.Body).Decode(out)
}

// chain reads a node's genesis binding (ShardChainID), the signing domain of
// account transactions, from /v1/node: composed protocols publish version
// "1/<hex binding>". The node must serve network.
func (c client) chain(ctx context.Context, api, network string) (core.ID, error) {
	var r struct {
		Protocol struct{ Name, Version, Network string } `json:"protocol"`
	}
	if e := c.get(ctx, api+"/v1/node", &r); e != nil {
		return "", e
	}
	if r.Protocol.Network != network {
		return "", fmt.Errorf("%s serves network %q, want %q", api, r.Protocol.Network, network)
	}
	return parseChain(r.Protocol.Version)
}

func parseChain(version string) (core.ID, error) {
	raw, ok := strings.CutPrefix(version, "1/")
	b, e := hex.DecodeString(raw)
	if !ok || e != nil || len(b) != 32 {
		return "", fmt.Errorf("protocol version %q carries no chain binding", version)
	}
	return core.ID(string(b)), nil
}

type headReply struct {
	ID        string `json:"id"`
	Data      []byte `json:"data"`
	StateRoot string `json:"stateRoot"`
}

func (c client) head(ctx context.Context, api string) (header, string, error) {
	var r headReply
	if e := c.get(ctx, api+"/v1/chain/head", &r); e != nil {
		return header{}, "", e
	}
	h, e := decodeHeader(r.ID, r.Data)
	return h, r.StateRoot, e
}

func (c client) block(ctx context.Context, api, id string) (header, error) {
	var r headReply
	if e := c.get(ctx, api+"/v1/blocks/"+id, &r); e != nil {
		return header{}, e
	}
	return decodeHeader(r.ID, r.Data)
}

// buildCommit is set by the drill build (-ldflags -X main.buildCommit=...);
// the restart checks refuse records written by another commit.
var buildCommit = "dev"

// recordFormat versions the restart-check record (.txs.json).
const recordFormat = "s5x-record/2"

// Report is the probe result written as JSON.
type Report struct {
	Commit        string        `json:"commit"`
	Platform      string        `json:"platformId"`
	Shard         uint32        `json:"shard"`
	Members       int           `json:"members"`
	SlotSeconds   int64         `json:"slotSeconds"`
	Started       time.Time     `json:"started"`
	Ended         time.Time     `json:"ended"`
	PollInterval  string        `json:"pollInterval"`
	Heights       [2]uint64     `json:"heights"` // canonical [first, last] analysed
	Slots         SlotStats     `json:"slots"`
	Drift         DriftStats    `json:"drift"`
	Rotation      RotationStats `json:"rotation"`
	Consistency   Consistency   `json:"consistency"`
	Nodes         []NodeStats   `json:"nodes"`
	Transfers     *TxStats      `json:"transfers,omitempty"`
	Pass          bool          `json:"pass"`
	Failures      []string      `json:"failures"`
	MissedDetails []MissedSlot  `json:"missedSlots"`
}
type SlotStats struct {
	Range        [2]uint64 `json:"range"`
	Total        int       `json:"total"`
	Produced     int       `json:"produced"`
	Missed       int       `json:"missed"`
	MissRate     float64   `json:"missRate"`
	Orphaned     int       `json:"orphaned"` // sealed blocks seen as some head, not canonical
	MaxGapSlots  uint64    `json:"maxGapSlots"`
	MeanInterval float64   `json:"meanIntervalSeconds"`
}
type MissedSlot struct {
	Slot     uint64 `json:"slot"`
	Expected string `json:"expected"`
}
type DriftStats struct {
	Samples int `json:"samples"`
	// TimestampSkew is header timestamp − slot start (seconds; whole-second clock).
	TimestampSkewMax int64 `json:"timestampSkewMaxSeconds"`
	// FirstSeen: first node reporting the block as head − slot start.
	FirstSeenMs Dist `json:"firstSeenMs"`
	// AllSeen: every reachable node at or above the height − slot start.
	AllSeenMs Dist `json:"allSeenMs"`
}
type Dist struct {
	P50 int64 `json:"p50"`
	P95 int64 `json:"p95"`
	P99 int64 `json:"p99"`
	Max int64 `json:"max"`
}
type RotationStats struct {
	Checked   int      `json:"checked"`
	Wrong     int      `json:"wrong"`
	Producers int      `json:"distinctProducers"`
	Silent    []string `json:"silentMembers"` // members whose slots all missed
}
type Consistency struct {
	CommonHeight   uint64 `json:"commonHeight"`
	HeightsChecked int    `json:"heightsChecked"`
	ForkedHeights  int    `json:"forkedHeights"`
	RootSamples    int    `json:"stateRootSamples"`
	RootMismatches int    `json:"stateRootMismatches"`
}
type NodeStats struct {
	Member    string   `json:"member"`
	Height    uint64   `json:"height"`
	Lag       uint64   `json:"lag"`
	Reachable bool     `json:"reachable"`
	Outages   []Outage `json:"outages,omitempty"`
}
type Outage struct {
	Down      time.Time `json:"down"`
	Up        time.Time `json:"up"`
	CatchUpMs int64     `json:"catchUpMs"` // up → height ≥ network head; -1 never
}
type TxStats struct {
	Rate      float64 `json:"rate"`
	Submitted int     `json:"submitted"`
	Rejected  int     `json:"rejected"`
	Included  int     `json:"included"` // in a block (lookup returned a block ID)
	// Final-chain checks on one reachable node at the end (FinalNode), up
	// to its finalized height FinalHeight: FinalChain counts included
	// transfers whose block is on that chain (inclusion, not yet execution
	// success); Receipts those with a success receipt in the same block;
	// Occurrences counts our transfer IDs found decoding every final-chain
	// body and Duplicates the IDs found more than once.
	FinalNode    string   `json:"finalNode"`
	FinalHeight  uint64   `json:"finalHeight"`
	FinalBlockID string   `json:"finalBlockId"`
	FinalChain   int      `json:"finalChain"`
	Receipts     int      `json:"receipts"`
	Occurrences  int      `json:"occurrences"`
	Duplicates   int      `json:"duplicates"`
	Errors       []string `json:"errors,omitempty"`
}

type nodeState struct {
	NodeLayout
	up      bool
	seen    bool
	height  uint64
	outages []Outage
	waiting *Outage // up again, not yet caught up
}

type probe struct {
	c           client
	mf          *shard.Manifest
	sh          *shard.Shard
	nodes       []*nodeState
	mu          sync.Mutex
	blocks      map[string]header
	firstSeen   map[string]time.Time
	allSeen     map[uint64]time.Time
	roots       map[uint64]map[string]string // height → block ID → set of local roots
	rootSamp    int
	rootBad     int
	maxHeight   uint64
	startHeight uint64
}

func runProbe(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("probe", flag.ContinueOnError)
	layoutPath := f.String("network", "data/shardnet/network.json", "network.json from init")
	id := f.Uint("shard", 0, "shard to observe")
	duration := f.Duration("duration", 5*time.Minute, "observation time")
	poll := f.Duration("poll", 100*time.Millisecond, "head polling interval")
	settle := f.Duration("settle", 6*time.Second, "extra time for every node to reach the last height")
	rate := f.Float64("tx-rate", 0, "transfers per second from the funded test accounts (0: none)")
	out := f.String("report", "", "write the JSON report here")
	maxMiss := f.Float64("max-miss-rate", 0.02, "fail when missed/total slots exceeds this")
	if e := f.Parse(args); e != nil {
		return e
	}
	raw, e := os.ReadFile(*layoutPath)
	if e != nil {
		return e
	}
	var layout Layout
	if e = json.Unmarshal(raw, &layout); e != nil {
		return e
	}
	mf, e := shard.Load(layout.Manifest)
	if e != nil {
		return e
	}
	if hexID(mf) != layout.PlatformID {
		return fmt.Errorf("network.json does not match %s", layout.Manifest)
	}
	sh, e := mf.Shard(uint32(*id))
	if e != nil {
		return e
	}
	sl := layout.Shards[*id]
	p := &probe{c: client{&http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 4}}}, mf: mf, sh: sh,
		blocks: map[string]header{}, firstSeen: map[string]time.Time{}, allSeen: map[uint64]time.Time{}, roots: map[uint64]map[string]string{}}
	for _, n := range sl.Nodes {
		p.nodes = append(p.nodes, &nodeState{NodeLayout: n})
	}
	rep := Report{Commit: buildCommit, Platform: layout.PlatformID, Shard: sh.ID, Members: len(sh.Members), SlotSeconds: mf.SlotSeconds, Started: time.Now(), PollInterval: poll.String(), Failures: []string{}}

	p.tick(ctx)
	p.startHeight = p.maxHeight
	run, cancel := context.WithTimeout(ctx, *duration)
	defer cancel()
	var tx *TxStats
	var txWait sync.WaitGroup
	var txIDs []string
	if *rate > 0 {
		tx = &TxStats{Rate: *rate}
		txWait.Add(1)
		go func() { defer txWait.Done(); txIDs = p.load(run, sl.Faucet, *rate, tx) }()
	}
	t := time.NewTicker(*poll)
	for done := false; !done; {
		select {
		case <-run.Done():
			done = true
		case <-t.C:
			p.tick(ctx)
		}
	}
	t.Stop()
	txWait.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	end := p.maxHeight
	deadline := time.Now().Add(*settle)
	for time.Now().Before(deadline) {
		p.tick(ctx)
		time.Sleep(*poll)
	}
	rep.Ended = time.Now()
	p.analyse(ctx, &rep, end, *maxMiss)
	if tx != nil {
		var blocks map[string]string
		tx.Included, blocks = p.included(ctx, txIDs)
		success := p.finalChain(ctx, blocks, tx)
		rep.Transfers = tx
		if *out != "" {
			// Record for the restart checks: the final block before the
			// restart and the transfers final with a success receipt.
			raw, _ := json.MarshalIndent(map[string]any{"format": recordFormat, "commit": buildCommit, "finalNode": tx.FinalNode, "finalHeight": tx.FinalHeight, "finalBlockId": tx.FinalBlockID,
				"included": blocks, "finalSuccess": success}, "", " ")
			if e = os.WriteFile(*out+".txs.json", raw, 0644); e != nil {
				return e
			}
		}
		if tx.Submitted == 0 || tx.Included < tx.Submitted {
			rep.Failures = append(rep.Failures, fmt.Sprintf("transfers: %d submitted, %d included", tx.Submitted, tx.Included))
		}
	}
	rep.Pass = len(rep.Failures) == 0
	data, _ := json.MarshalIndent(rep, "", "  ")
	if *out != "" {
		if e = os.WriteFile(*out, append(data, '\n'), 0644); e != nil {
			return e
		}
	}
	summarize(rep)
	if !rep.Pass {
		return fmt.Errorf("probe failed: %v", rep.Failures)
	}
	return nil
}

// tick polls every node's head once, concurrently.
func (p *probe) tick(ctx context.Context) {
	type res struct {
		h    header
		root string
		err  error
	}
	results := make([]res, len(p.nodes))
	var wg sync.WaitGroup
	for i, n := range p.nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, root, e := p.c.head(ctx, n.API)
			results[i] = res{h, root, e}
		}()
	}
	wg.Wait()
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, r := range results {
		n := p.nodes[i]
		if r.err != nil {
			if n.up || !n.seen {
				n.outages = append(n.outages, Outage{Down: now, CatchUpMs: -1})
			}
			n.up, n.seen, n.waiting = false, true, nil
			continue
		}
		if !n.up && n.seen && len(n.outages) > 0 {
			o := &n.outages[len(n.outages)-1]
			o.Up = now
			n.waiting = o
		}
		n.up, n.seen, n.height = true, true, r.h.Height
		if _, ok := p.blocks[r.h.ID]; !ok {
			p.blocks[r.h.ID] = r.h
			p.firstSeen[r.h.ID] = now
		}
		if r.h.Height > p.maxHeight {
			p.maxHeight = r.h.Height
		}
		byID := p.roots[r.h.Height]
		if byID == nil {
			byID = map[string]string{}
			p.roots[r.h.Height] = byID
		}
		if prev, ok := byID[r.h.ID]; ok {
			p.rootSamp++
			if prev != r.root {
				p.rootBad++
			}
		} else {
			byID[r.h.ID] = r.root
		}
		if r.root != r.h.StateRoot {
			p.rootBad++ // local ledger root differs from the committed header
		}
	}
	min := uint64(1<<63 - 1)
	anyUp := false
	for _, n := range p.nodes {
		if n.up {
			anyUp = true
			if n.height < min {
				min = n.height
			}
		}
		if n.waiting != nil && n.up && n.height >= p.maxHeight {
			n.waiting.CatchUpMs = now.Sub(n.waiting.Up).Milliseconds()
			n.waiting = nil
		}
	}
	if anyUp {
		for h := min; h > 0; h-- {
			if _, ok := p.allSeen[h]; ok {
				break
			}
			p.allSeen[h] = now
		}
	}
}

// chain walks one node's canonical chain from its head down to height from.
func (p *probe) chain(ctx context.Context, n *nodeState, from uint64) (map[uint64]header, error) {
	h, _, e := p.c.head(ctx, n.API)
	if e != nil {
		return nil, e
	}
	out := map[uint64]header{h.Height: h}
	for h.Height > from {
		p.mu.Lock()
		parent, ok := p.blocks[h.Parent]
		p.mu.Unlock()
		if !ok {
			if parent, e = p.c.block(ctx, n.API, h.Parent); e != nil {
				return nil, e
			}
			p.mu.Lock()
			p.blocks[parent.ID] = parent
			p.mu.Unlock()
		}
		h = parent
		out[h.Height] = h
	}
	return out, nil
}

func (p *probe) analyse(ctx context.Context, rep *Report, end uint64, maxMiss float64) {
	fail := func(f string, a ...any) { rep.Failures = append(rep.Failures, fmt.Sprintf(f, a...)) }
	from := p.startHeight
	chains := make([]map[uint64]header, len(p.nodes))
	common := uint64(1<<63 - 1)
	var top uint64
	for i, n := range p.nodes {
		c, e := p.chain(ctx, n, from)
		st := NodeStats{Member: n.Member, Reachable: e == nil, Outages: n.outages}
		if e != nil {
			fail("node %s unreachable at the end: %v", n.Member, e)
		} else {
			chains[i] = c
			for h := range c {
				st.Height = max(st.Height, h)
			}
			common = min(common, st.Height)
			top = max(top, st.Height)
		}
		rep.Nodes = append(rep.Nodes, st)
	}
	for i := range rep.Nodes {
		if rep.Nodes[i].Reachable {
			rep.Nodes[i].Lag = top - rep.Nodes[i].Height
		}
		for _, o := range rep.Nodes[i].Outages {
			if !o.Up.IsZero() && o.CatchUpMs < 0 {
				fail("node %s restarted at %s but never caught up", rep.Nodes[i].Member, o.Up.Format(time.TimeOnly))
			}
		}
	}
	var ref map[uint64]header
	for _, c := range chains {
		if c != nil {
			ref = c
			break
		}
	}
	if ref == nil {
		fail("no reachable node")
		return
	}
	// Consistency: every node agrees on the block (and so its state root) at each height.
	rep.Consistency.CommonHeight = common
	for h := from; h <= common; h++ {
		rep.Consistency.HeightsChecked++
		for _, c := range chains {
			if c != nil && (c[h].ID != ref[h].ID || c[h].StateRoot != ref[h].StateRoot) {
				rep.Consistency.ForkedHeights++
				break
			}
		}
	}
	p.mu.Lock()
	rep.Consistency.RootSamples, rep.Consistency.RootMismatches = p.rootSamp, p.rootBad
	p.mu.Unlock()
	if rep.Consistency.ForkedHeights > 0 {
		fail("%d heights differ between nodes", rep.Consistency.ForkedHeights)
	}
	if rep.Consistency.RootMismatches > 0 {
		fail("%d state root mismatches", rep.Consistency.RootMismatches)
	}
	if common < end {
		fail("common height %d below the observed head %d after settling", common, end)
	}
	// Slots, rotation, drift over canonical blocks (from, end].
	last := min(end, common)
	rep.Heights = [2]uint64{from + 1, last}
	if last <= from {
		fail("no blocks produced during the probe")
		return
	}
	prevSlot, _ := p.mf.Slot(ref[from].Timestamp)
	firstSlot := prevSlot + 1
	produced := map[string]bool{}
	assigned := map[string]bool{}
	var first, all []int64
	var lastSlot uint64
	for h := from + 1; h <= last; h++ {
		b := ref[h]
		slot, start := p.mf.Slot(b.Timestamp)
		for s := prevSlot + 1; s < slot; s++ {
			exp := p.sh.Expected(s).ID
			rep.MissedDetails = append(rep.MissedDetails, MissedSlot{s, exp})
			assigned[exp] = true
		}
		rep.Slots.MaxGapSlots = max(rep.Slots.MaxGapSlots, slot-prevSlot)
		prevSlot, lastSlot = slot, slot
		exp := p.sh.Expected(slot).ID
		assigned[exp] = true
		rep.Rotation.Checked++
		if b.Producer != exp {
			rep.Rotation.Wrong++
		}
		produced[b.Producer] = true
		rep.Drift.TimestampSkewMax = max(rep.Drift.TimestampSkewMax, b.Timestamp-start)
		slotStart := time.Unix(start, 0)
		p.mu.Lock()
		if t, ok := p.firstSeen[b.ID]; ok {
			first = append(first, t.Sub(slotStart).Milliseconds())
		}
		if t, ok := p.allSeen[h]; ok {
			all = append(all, t.Sub(slotStart).Milliseconds())
		}
		p.mu.Unlock()
	}
	rep.Slots.Range = [2]uint64{firstSlot, lastSlot}
	rep.Slots.Total = int(lastSlot - firstSlot + 1)
	rep.Slots.Produced = int(last - from)
	rep.Slots.Missed = len(rep.MissedDetails)
	rep.Slots.MissRate = float64(rep.Slots.Missed) / float64(rep.Slots.Total)
	rep.Slots.MeanInterval = float64(ref[last].Timestamp-ref[from].Timestamp) / float64(last-from)
	canonical := map[string]bool{}
	for _, b := range ref {
		canonical[b.ID] = true
	}
	p.mu.Lock()
	for id, b := range p.blocks {
		if b.Height > from && b.Height <= last && !canonical[id] {
			rep.Slots.Orphaned++
		}
	}
	p.mu.Unlock()
	rep.Rotation.Producers = len(produced)
	for _, v := range p.sh.Members {
		if assigned[v.ID] && !produced[v.ID] {
			rep.Rotation.Silent = append(rep.Rotation.Silent, v.ID)
		}
	}
	rep.Drift.Samples = len(first)
	rep.Drift.FirstSeenMs, rep.Drift.AllSeenMs = dist(first), dist(all)
	if rep.Rotation.Wrong > 0 {
		fail("%d blocks signed by an unscheduled member", rep.Rotation.Wrong)
	}
	if rep.Slots.MissRate > maxMiss {
		fail("miss rate %.4f above %.4f", rep.Slots.MissRate, maxMiss)
	}
}

func dist(v []int64) Dist {
	if len(v) == 0 {
		return Dist{}
	}
	slices.Sort(v)
	at := func(q float64) int64 { return v[min(len(v)-1, int(q*float64(len(v))))] }
	return Dist{at(0.5), at(0.95), at(0.99), v[len(v)-1]}
}

func summarize(r Report) {
	fmt.Printf("shard %d, %d members, slot %ds, %s → %s\n", r.Shard, r.Members, r.SlotSeconds, r.Started.Format(time.TimeOnly), r.Ended.Format(time.TimeOnly))
	fmt.Printf("heights %d..%d  slots %d..%d: produced %d, missed %d (%.2f%%), orphaned %d, max gap %d slots, mean interval %.3fs\n",
		r.Heights[0], r.Heights[1], r.Slots.Range[0], r.Slots.Range[1], r.Slots.Produced, r.Slots.Missed, 100*r.Slots.MissRate, r.Slots.Orphaned, r.Slots.MaxGapSlots, r.Slots.MeanInterval)
	fmt.Printf("rotation: %d checked, %d wrong, %d distinct producers, silent %v\n", r.Rotation.Checked, r.Rotation.Wrong, r.Rotation.Producers, r.Rotation.Silent)
	fmt.Printf("drift (ms after slot start): first seen p50 %d p95 %d max %d; all nodes p50 %d p95 %d max %d; timestamp skew ≤ %ds\n",
		r.Drift.FirstSeenMs.P50, r.Drift.FirstSeenMs.P95, r.Drift.FirstSeenMs.Max, r.Drift.AllSeenMs.P50, r.Drift.AllSeenMs.P95, r.Drift.AllSeenMs.Max, r.Drift.TimestampSkewMax)
	fmt.Printf("consistency: %d heights up to %d, %d forked; %d root samples, %d mismatches\n", r.Consistency.HeightsChecked, r.Consistency.CommonHeight, r.Consistency.ForkedHeights, r.Consistency.RootSamples, r.Consistency.RootMismatches)
	for _, n := range r.Nodes {
		for _, o := range n.Outages {
			fmt.Printf("node %s: down %s, up %s, caught up in %dms\n", n.Member, o.Down.Format(time.TimeOnly), o.Up.Format(time.TimeOnly), o.CatchUpMs)
		}
	}
	if r.Transfers != nil {
		fmt.Printf("transfers: %.1f/s, %d submitted, %d rejected, %d in a block; final chain of %s up to %d: %d included, %d success receipts, %d occurrences, %d duplicated\n", r.Transfers.Rate, r.Transfers.Submitted, r.Transfers.Rejected, r.Transfers.Included, r.Transfers.FinalNode, r.Transfers.FinalHeight, r.Transfers.FinalChain, r.Transfers.Receipts, r.Transfers.Occurrences, r.Transfers.Duplicates)
	}
	if r.Pass {
		fmt.Println("PASS")
	} else {
		fmt.Println("FAIL:", r.Failures)
	}
}

// sender is one funded test account; it always submits to the same node, as
// a wallet does, and moves to the next node only on transport failure.
type sender struct {
	key     ed25519.PrivateKey
	address string
	nonce   uint64
	node    int
	// unconfirmed holds submitted transfers by nonce. Pools are in memory:
	// a crashed node loses entries it had not relayed yet, so after a failover
	// the sender resubmits everything above the chain nonce, like a wallet.
	unconfirmed map[uint64][]byte
	failed      bool
}

// load spreads transfers at rate over the shard's test accounts.
func (p *probe) load(ctx context.Context, f Faucet, rate float64, st *TxStats) []string {
	note := func(e error) {
		if len(st.Errors) < 10 {
			st.Errors = append(st.Errors, e.Error())
		}
	}
	if len(f.Accounts) == 0 {
		note(fmt.Errorf("shard has no funded test accounts"))
		return nil
	}
	store, e := openStore(f.Keystore)
	if e != nil {
		note(e)
		return nil
	}
	// One transfer per sender per second keeps every sender far inside the
	// pool's nonce window; loading only those keys bounds the KDF cost. The
	// last account stays free for `isolation`.
	if need := max(8, int(math.Ceil(rate))); need < len(f.Accounts)-1 {
		f.Accounts = f.Accounts[:need]
	}
	senders := make([]*sender, len(f.Accounts))
	errs := make([]error, len(f.Accounts))
	var wg sync.WaitGroup
	// Each read pays the keystore KDF (scrypt, 128 MiB): unbounded, 32 at
	// once swap a host that also runs 42 nodes.
	kdf := make(chan struct{}, 4)
	for i, a := range f.Accounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			kdf <- struct{}{}
			raw, e := store.Get(ctx, keycap.ID(a.Key))
			<-kdf
			if e != nil {
				errs[i] = e
				return
			}
			// Read the nonce from the first node that answers, starting at
			// the sender's own: offline members are skipped, not fatal.
			for k := range p.nodes {
				node := (i + k) % len(p.nodes)
				var acct struct {
					Nonce uint64 `json:"nonce,string"`
				}
				if errs[i] = p.c.get(ctx, p.nodes[node].API+"/v1/accounts/"+a.Address, &acct); errs[i] == nil {
					senders[i] = &sender{key: ed25519.PrivateKey(raw), address: a.Address, nonce: acct.Nonce, node: node, unconfirmed: map[uint64][]byte{}}
					break
				}
			}
		}()
	}
	wg.Wait()
	defer func() {
		for _, s := range senders {
			if s != nil {
				clear(s.key)
			}
		}
	}()
	for _, e := range errs {
		if e != nil {
			note(e)
			return nil
		}
	}
	var chain core.ID
	for _, n := range p.nodes {
		if chain, e = p.c.chain(ctx, n.API, p.mf.Network(p.sh.ID)); e == nil {
			break
		}
	}
	if e != nil {
		note(e)
		return nil
	}
	var ids []string
	t := time.NewTicker(time.Duration(float64(time.Second) / rate))
	defer t.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return ids
		case <-t.C:
		}
		s := senders[i%len(senders)]
		if s.failed && !p.resubmit(ctx, s) {
			continue
		}
		var to assetcap.Address
		for {
			_, _ = rand.Read(to[:])
			if p.mf.Home(to) == p.sh.ID {
				break
			}
		}
		raw := account.Transaction{Kind: account.KindTransfer, Shard: account.ShardID(p.sh.ID), Nonce: s.nonce + 1, To: to, Amount: 1}
		if e = raw.Sign(ctx, gcked.Key(s.key), chain); e != nil {
			note(e)
			return ids
		}
		tx, e := account.Wrap(raw, chain)
		if e != nil {
			note(e)
			return ids
		}
		data, _ := json.Marshal(raw)
		if e = p.submit(ctx, s, data); e != nil {
			if ctx.Err() == nil {
				note(e)
				if !s.failed {
					st.Rejected++
				}
			}
			continue
		}
		s.unconfirmed[raw.Nonce] = data
		s.nonce++
		st.Submitted++
		ids = append(ids, hex.EncodeToString([]byte(tx.ID())))
	}
}

// submit posts one encoded transfer to the sender's node. A transport
// failure moves the sender to the next node and marks it for resubmission.
func (p *probe) submit(ctx context.Context, s *sender, data []byte) error {
	body, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(data)})
	n := p.nodes[s.node]
	req, _ := http.NewRequestWithContext(ctx, "POST", n.API+"/v1/transactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r, e := p.c.http.Do(req)
	if e != nil {
		s.node = (s.node + 1) % len(p.nodes)
		s.failed = true
		return e
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 512))
	r.Body.Close()
	if r.StatusCode != 202 && r.StatusCode != 200 {
		return fmt.Errorf("%s: %d %s", n.Member, r.StatusCode, b)
	}
	return nil
}

// resubmit sends, in nonce order, every transfer above the chain nonce to the
// sender's current node. Identical transactions keep their IDs, so copies
// still pooled elsewhere are harmless.
func (p *probe) resubmit(ctx context.Context, s *sender) bool {
	var acct struct {
		Nonce uint64 `json:"nonce,string"`
	}
	if p.c.get(ctx, p.nodes[s.node].API+"/v1/accounts/"+s.address, &acct) != nil {
		s.node = (s.node + 1) % len(p.nodes)
		return false
	}
	for n := range s.unconfirmed {
		if n <= acct.Nonce {
			delete(s.unconfirmed, n)
		}
	}
	for n := acct.Nonce + 1; n <= s.nonce; n++ {
		if data, ok := s.unconfirmed[n]; ok {
			if p.submit(ctx, s, data) != nil {
				return false
			}
		}
	}
	s.failed = false
	return true
}

// included counts submitted transfers found in a block on a reachable node,
// waiting up to 20 s for the last ones to be included.
func (p *probe) included(ctx context.Context, ids []string) (int, map[string]string) {
	var apis []string
	p.mu.Lock()
	for _, n := range p.nodes {
		if n.up {
			apis = append(apis, n.API)
		}
	}
	p.mu.Unlock()
	if len(apis) == 0 {
		return 0, nil
	}
	api := apis[0]
	found := make([]bool, len(ids))
	blocks := map[string]string{} // tx ID -> block ID
	count := 0
	deadline := time.Now().Add(20 * time.Second)
	for {
		for i, id := range ids {
			if found[i] {
				continue
			}
			// Only a transfer in a block counts: the lookup also answers
			// for pooled ones ("pending").
			var out struct {
				Status  string `json:"status"`
				BlockID string `json:"blockId"`
			}
			if p.c.get(ctx, api+"/v1/transactions/"+id, &out) == nil && out.BlockID != "" && out.Status != "pending" {
				found[i] = true
				blocks[id] = out.BlockID
				count++
			}
		}
		if count == len(ids) || time.Now().After(deadline) || ctx.Err() != nil {
			return count, blocks
		}
		time.Sleep(time.Second)
	}
}

// finalChain checks the included transfers against the finalized chain of
// the first reachable node (head finality field; S5x non-root shards report
// signer finality on /v1/finality/support).
// It returns the final transfers with a success receipt: ID -> block and
// receipt bytes.
func (p *probe) finalChain(ctx context.Context, blocks map[string]string, st *TxStats) map[string]finalTx {
	success := map[string]finalTx{}
	for _, n := range p.nodes {
		var hr headReply
		if p.c.get(ctx, n.API+"/v1/chain/head", &hr) != nil {
			continue
		}
		var env composed.Envelope
		if json.Unmarshal(hr.Data, &env) != nil {
			continue
		}
		var fin struct{ Finalized struct{ Height uint64 } }
		_ = json.Unmarshal(env.Header.Finality, &fin)
		height := fin.Finalized.Height
		var support struct {
			Height uint64 `json:"height"`
		}
		if p.c.get(ctx, n.API+"/v1/finality/support", &support) == nil {
			height = support.Height
		}
		chainID, e := p.c.chain(ctx, n.API, p.mf.Network(p.sh.ID))
		if e != nil {
			continue
		}
		chain, e := p.chain(ctx, n, 0)
		if e != nil {
			continue
		}
		st.FinalNode, st.FinalHeight = n.Member, height
		if b, ok := chain[height]; ok {
			st.FinalBlockID = b.ID
		}
		final := map[string]bool{}
		for h := uint64(1); h <= height; h++ {
			if b, ok := chain[h]; ok {
				final[b.ID] = true
			}
		}
		for id, bid := range blocks {
			if !final[bid] {
				continue
			}
			st.FinalChain++
			var r struct {
				Data    []byte `json:"data"`
				BlockID string `json:"blockId"`
			}
			if p.c.get(ctx, n.API+"/v1/receipts/"+id, &r) == nil && r.BlockID == bid && bytes.Equal(r.Data, account.TransferReceipt) {
				st.Receipts++
				success[id] = finalTx{BlockID: bid, Receipt: r.Data}
			}
		}
		// Every final-chain body, decoded: each of our transfers exactly once.
		seen := map[string]int{}
		for h := uint64(1); h <= height; h++ {
			b, ok := chain[h]
			if !ok {
				continue
			}
			var r headReply
			if p.c.get(ctx, n.API+"/v1/blocks/"+b.ID, &r) != nil {
				continue
			}
			var benv composed.Envelope
			if json.Unmarshal(r.Data, &benv) != nil {
				continue
			}
			for _, raw := range benv.Transactions {
				var t account.Transaction
				if json.Unmarshal(raw, &t) != nil {
					continue
				}
				w, e := account.Wrap(t, chainID)
				if e != nil {
					continue
				}
				id := hex.EncodeToString([]byte(w.ID()))
				if _, ours := blocks[id]; ours {
					seen[id]++
				}
			}
		}
		for _, c := range seen {
			st.Occurrences += c
			if c > 1 {
				st.Duplicates++
			}
		}
		return success
	}
	return success
}

type finalTx struct {
	BlockID string `json:"blockId"`
	Receipt []byte `json:"receipt"`
}
