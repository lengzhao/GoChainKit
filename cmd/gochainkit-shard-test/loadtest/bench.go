package loadtest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	shardkeys "github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/keys"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/nodeapi"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/workspace"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/shard"
)

// BenchReport is the throughput result of `bench`: only transfers it signed
// itself and found in finalized canonical blocks count. A transfer that fails
// execution invalidates its whole block (model/account), so every included
// transfer succeeded. Blocks without transactions and other transactions add nothing.
type BenchReport struct {
	Platform    string          `json:"platformId"`
	Shard       uint64          `json:"shard"`
	Members     int             `json:"members"`
	SlotSeconds int64           `json:"slotSeconds"`
	Host        BenchHost       `json:"host"`
	Rate        float64         `json:"targetRate"`
	Accounts    int             `json:"accounts"`
	TransferFee assetcap.Amount `json:"transferFee"`
	Started     time.Time       `json:"started"`
	Ended       time.Time       `json:"ended"`
	// Window is the stable measurement window: blocks whose slot starts in
	// [Started+warmup, Ended) are counted.
	Window      [2]time.Time `json:"window"`
	WindowSlots int          `json:"windowSlots"`
	Heights     [2]uint64    `json:"windowHeights"`

	Submitted    int64   `json:"submitted"`      // accepted by a node (202/200)
	SubmitErrors int64   `json:"submitErrors"`   // rejected or transport errors (retried)
	SubmitRate   float64 `json:"submitRatePerS"` // achieved offered load in the window

	// Finalized counts own transfers (deduplicated by ID) in finalized blocks
	// of the window; TPS divides it by the window length.
	Finalized         int     `json:"finalized"`
	TPS               float64 `json:"finalizedTps"`
	Blocks            int     `json:"blocks"`
	ZeroTxBlocks      int     `json:"zeroTxBlocks"`
	PlaceholderBlocks int     `json:"placeholderBlocks"`
	MaxBlockTxs       int     `json:"maxBlockTransactions"`
	MeanBlockTxs      float64 `json:"meanBlockTransactions"`
	Duplicates        int     `json:"duplicates"` // own IDs seen in more than one canonical block (must be 0)
	ForeignTxs        int     `json:"foreignTransactions"`
	FinalLatency      Dist    `json:"finalityLatencyMs"`  // submit → first head whose header finalizes the block
	IncludeLatency    Dist    `json:"inclusionLatencyMs"` // submit → block first seen as head
	// Backlog is own transfers submitted in the window and not finalized
	// when the window closed; Unfinalized those still missing after settle.
	Backlog       int      `json:"backlogAtWindowEnd"`
	Unfinalized   int      `json:"unfinalizedAfterSettle"`
	FailureRate   float64  `json:"failureRate"` // (submit errors + unfinalized) / attempts
	FinalizedHead uint64   `json:"finalizedHeight"`
	Errors        []string `json:"errors,omitempty"`
}
type BenchHost struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	CPUs   int    `json:"cpus"`
	Go     string `json:"go"`
	Commit string `json:"commit,omitempty"`
}

type benchTx struct {
	id      string
	sent    time.Time
	account int
}

type benchKey struct {
	Address string `json:"address"`
	Key     string `json:"key"` // hex ed25519 private key
}

// keyCache is the optional unencrypted CBOR cache of decrypted test keys, bound to
// the network it was made for.
type keyCache struct {
	Platform string     `json:"platformId"`
	Shard    uint64     `json:"shard"`
	Keys     []benchKey `json:"keys"`
}

// benchKeys returns the private keys of the first n faucet accounts. Each
// keystore read pays scrypt (128 MiB), so keys are decrypted in parallel and
// by default kept in memory only. With cache set, decrypted test keys are
// also written there (0600) for stepped runs; a cache is used only when it
// names this platform and shard and every key derives its account's
// address, so a cache from another network is refused, never used.
func benchKeys(ctx context.Context, platform string, shardID uint64, f workspace.Faucet, cache string, n int) ([]benchKey, error) {
	if n > len(f.Accounts) {
		return nil, fmt.Errorf("need %d accounts, network has %d", n, len(f.Accounts))
	}
	if cache != "" {
		raw, e := os.ReadFile(cache)
		switch {
		case e == nil:
			var c keyCache
			if e = wirecodec.Unmarshal(raw, &c); e != nil {
				return nil, fmt.Errorf("key cache %s: %w", cache, e)
			}
			if c.Platform != platform || c.Shard != shardID {
				return nil, fmt.Errorf("key cache %s belongs to platform %s shard %d, not %s shard %d; remove it", cache, c.Platform, c.Shard, platform, shardID)
			}
			if len(c.Keys) >= n {
				if e = checkKeys(f, c.Keys[:n]); e != nil {
					return nil, fmt.Errorf("key cache %s: %w; remove it", cache, e)
				}
				return c.Keys[:n], nil
			}
		case !os.IsNotExist(e):
			return nil, e
		}
	}
	store, e := shardkeys.OpenStore(f.Keystore)
	if e != nil {
		return nil, e
	}
	keys := make([]benchKey, n)
	errs := make([]error, n)
	sem := make(chan struct{}, max(1, runtime.NumCPU()/2))
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			raw, e := store.Get(ctx, keycap.ID(f.Accounts[i].Key))
			keys[i], errs[i] = benchKey{Address: f.Accounts[i].Address, Key: hex.EncodeToString(raw)}, e
		}()
	}
	wg.Wait()
	if e = errors.Join(errs...); e != nil {
		return nil, e
	}
	if e = checkKeys(f, keys); e != nil {
		return nil, e
	}
	if cache != "" {
		raw, _ := wirecodec.Marshal(keyCache{Platform: platform, Shard: shardID, Keys: keys})
		if e = os.WriteFile(cache, raw, 0o600); e != nil {
			return nil, e
		}
	}
	return keys, nil
}

// checkKeys requires key i to be the private key of faucet account i.
func checkKeys(f workspace.Faucet, keys []benchKey) error {
	for i, k := range keys {
		b, e := hex.DecodeString(k.Key)
		if e != nil || len(b) != ed25519.PrivateKeySize {
			return fmt.Errorf("key %d is not an ed25519 private key", i)
		}
		t := account.Transaction{PublicKey: ed25519.PrivateKey(b).Public().(ed25519.PublicKey)}
		addr := t.Sender()
		if got := hex.EncodeToString(addr[:]); got != f.Accounts[i].Address || k.Address != got {
			return fmt.Errorf("key %d derives %s, account is %s", i, got, f.Accounts[i].Address)
		}
	}
	return nil
}

func runBench(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("bench", flag.ContinueOnError)
	layoutPath := f.String("network", "data/shardnet/network.json", "network.json from init")
	id := f.Uint64("shard", 1, "shard to load")
	rate := f.Float64("rate", 1000, "offered transfers per second")
	nAcc := f.Int("accounts", 0, "sending accounts (default: rate, at most the funded accounts)")
	duration := f.Duration("duration", 3*time.Minute, "load time")
	warmup := f.Duration("warmup", 30*time.Second, "excluded from the start of the window")
	settle := f.Duration("settle", 20*time.Second, "after load, wait for the window's blocks to finalize")
	cache := f.String("key-cache", "", "optional unencrypted CBOR cache of the decrypted test keys (0600; default: memory only)")
	out := f.String("report", "", "write the JSON report here")
	minTPS := f.Float64("min-tps", 0, "fail when finalized TPS is below this")
	commit := f.String("commit", "", "source version recorded in the report")
	if e := f.Parse(args); e != nil {
		return e
	}
	raw, e := os.ReadFile(*layoutPath)
	if e != nil {
		return e
	}
	var layout workspace.Layout
	if e = json.Unmarshal(raw, &layout); e != nil {
		return e
	}
	mf, e := shard.Load(layout.Manifest)
	if e != nil {
		return e
	}
	sh, e := mf.Shard(*id)
	if e != nil {
		return e
	}
	if *id > uint64(len(layout.Shards)) || layout.Shards[*id-1].ID != *id {
		return fmt.Errorf("shard %d not in %s", *id, *layoutPath)
	}
	sl := layout.Shards[*id-1]
	n := *nAcc
	if n <= 0 {
		n = min(int(*rate), len(sl.Faucet.Accounts))
	}
	if e = benchParams(*rate, n, *duration, *warmup, *settle, len(sl.Nodes)); e != nil {
		return e
	}
	fmt.Fprintf(os.Stderr, "bench: loading %d test keys\n", n)
	keys, e := benchKeys(ctx, layout.PlatformID, sh.ID, sl.Faucet, *cache, n)
	if e != nil {
		return e
	}
	c := nodeapi.Client{HTTP: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConns: 4096, MaxIdleConnsPerHost: 512}}}
	nodes := sl.Nodes
	chain, e := c.Chain(ctx, nodes[0].API, mf.Network(sh.ID))
	if e != nil {
		return e
	}
	rep := BenchReport{Platform: layout.PlatformID, Shard: sh.ID, Members: len(sh.Members), SlotSeconds: mf.SlotSeconds, Rate: *rate, Accounts: n,
		Host: BenchHost{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), Go: runtime.Version(), Commit: *commit}}
	var errMu sync.Mutex
	note := func(e error) {
		errMu.Lock()
		if len(rep.Errors) < 20 {
			rep.Errors = append(rep.Errors, e.Error())
		}
		errMu.Unlock()
	}

	w := newFinWatch(c, nodes)
	// Pay the source chain's minimum transfer fee (S4 fee table; the
	// manifest entry is in force from height 0).
	fee := account.GasPrice(sh.Fees.GasPrice)
	rep.TransferFee = fee
	var txMu sync.Mutex
	sent := map[string]*benchTx{}
	var submitted, submitErr atomic.Int64

	senders := make([]*sender, n)
	for i, k := range keys {
		b, e := hex.DecodeString(k.Key)
		if e != nil || len(b) != ed25519.PrivateKeySize {
			return fmt.Errorf("bad cached key %d", i)
		}
		var acct struct {
			Nonce uint64 `json:"nonce,string"`
		}
		if e = c.Get(ctx, nodes[i%len(nodes)].API+"/v1/accounts/"+k.Address, &acct); e != nil {
			return e
		}
		senders[i] = &sender{key: ed25519.PrivateKey(b), address: k.Address, nonce: acct.Nonce, node: i % len(nodes)}
	}
	defer func() {
		for _, s := range senders {
			clear(s.key)
		}
	}()

	watchCtx, stopWatch := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() { defer close(watched); w.run(watchCtx) }()
	defer func() { stopWatch(); <-watched }()

	rep.Started = time.Now()
	load, stopLoad := context.WithTimeout(ctx, *duration)
	defer stopLoad()
	per := time.Duration(float64(time.Second) * float64(n) / *rate)
	var wg sync.WaitGroup
	for i, s := range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Spread start times so the offered load is smooth.
			select {
			case <-load.Done():
				return
			case <-time.After(per * time.Duration(i) / time.Duration(n)):
			}
			t := time.NewTicker(per)
			defer t.Stop()
			var pending []byte
			var pendingID string
			for {
				if pending == nil {
					// Accounts are per chain: any address is a valid recipient.
					var to assetcap.Address
					_, _ = rand.Read(to[:])
					raw := account.Transaction{Shard: account.ShardID(sh.ID), Nonce: s.nonce + 1, MaxFee: fee, Call: account.TransferCall(to, assetcap.Units(1))}
					if e := raw.Sign(load, gcked.Key(s.key), chain); e != nil {
						note(e)
						return
					}
					tx, e := account.Wrap(raw, chain)
					if e != nil {
						note(e)
						return
					}
					pending, _ = wirecodec.Marshal(raw)
					pendingID = string(tx.ID())
				}
				now := time.Now()
				if e := benchSubmit(load, c, nodes[s.node].API, pending); e != nil {
					if load.Err() != nil {
						return
					}
					submitErr.Add(1)
					note(fmt.Errorf("%s: %w", nodes[s.node].Member, e))
					s.node = (s.node + 1) % len(nodes) // retry the same nonce elsewhere
				} else {
					txMu.Lock()
					sent[pendingID] = &benchTx{id: pendingID, sent: now, account: i}
					txMu.Unlock()
					submitted.Add(1)
					s.nonce++
					pending = nil
				}
				select {
				case <-load.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	wg.Wait()
	rep.Ended = time.Now()
	fmt.Fprintf(os.Stderr, "bench: load done (%d submitted, %d errors); settling %s\n", submitted.Load(), submitErr.Load(), *settle)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(*settle):
	}
	// Join the watcher before reading what it recorded.
	stopWatch()
	<-watched
	rep.Submitted, rep.SubmitErrors = submitted.Load(), submitErr.Load()

	// Walk the canonical chain of node 0 down from its head.
	var head nodeapi.HeadReply
	if e = c.Get(ctx, nodes[0].API+"/v1/chain/head", &head); e != nil {
		return e
	}
	slotStart := func(ts int64) time.Time { return time.Unix(ts, 0) }
	winStart, winEnd := rep.Started.Add(*warmup), rep.Ended
	rep.Window = [2]time.Time{winStart, winEnd}
	var blocks []benchBlock
	var headers []composed.Envelope
	for cur := head; ; {
		var env composed.Envelope
		if e = wirecodec.Unmarshal(cur.Data, &env); e != nil {
			return e
		}
		if env.Header.Type != composed.ShardBlockType {
			return fmt.Errorf("expected shard header")
		}
		env.Header.Timestamp, e = mf.SlotTime(sh.Activation + env.Header.Height)
		if e != nil {
			return e
		}
		at := slotStart(env.Header.Timestamp)
		if env.Header.Height == 0 || at.Before(rep.Started) {
			break
		}
		b := benchBlock{placeholder: composed.IsPlaceholder(env), height: env.Header.Height, id: cur.ID, at: at}
		for _, d := range env.Transactions {
			var t account.Transaction
			if wirecodec.Unmarshal(d, &t) != nil {
				b.txs = append(b.txs, "")
				continue
			}
			w, e := account.Wrap(t, chain)
			if e != nil {
				b.txs = append(b.txs, "")
				continue
			}
			b.txs = append(b.txs, string(w.ID()))
		}
		blocks = append(blocks, b)
		env.Transactions = nil
		headers = append(headers, env)
		var next nodeapi.HeadReply
		if e = c.Get(ctx, nodes[0].API+"/v1/blocks/"+hex.EncodeToString(env.Header.Parent), &next); e != nil {
			return e
		}
		cur = next
	}
	slices.Reverse(blocks)
	slices.Reverse(headers)
	// Only credit a confirmation observed during the measurement window.
	var confirmations poa.Confirmations
	for i, env := range headers {

		at, ok := w.seen[blocks[i].id]
		if !ok {
			continue
		}
		j := i
		cp, err := confirmations.Update(ctx, env, func(id core.ID) (composed.Envelope, error) {
			j--
			if j < 0 {
				return composed.Envelope{}, core.ErrNotFound
			}
			return headers[j], nil
		})
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		id := hex.EncodeToString(cp.ID)
		if _, ok := w.finalized[id]; !ok {
			w.finalized[id] = at
		}
	}
	// Only blocks on the counted chain at or below a finalized checkpoint
	// observed with this block ID are final; a checkpoint at the same height
	// on another branch finalizes nothing here.
	finAt := finalTimes(blocks, w.finalized)
	for i := len(blocks) - 1; i >= 0; i-- {
		if _, ok := finAt[i]; ok {
			rep.FinalizedHead = blocks[i].height
			break
		}
	}
	counted := map[string]bool{}
	var finLat, incLat []int64
	sumTx := 0
	for i, b := range blocks {
		if b.at.Before(winStart) || !b.at.Before(winEnd) {
			continue
		}
		if rep.Heights[0] == 0 {
			rep.Heights[0] = b.height
		}
		rep.Heights[1] = b.height
		rep.Blocks++
		if b.placeholder {
			rep.PlaceholderBlocks++
		}
		if len(b.txs) == 0 {
			rep.ZeroTxBlocks++
		}
		rep.MaxBlockTxs = max(rep.MaxBlockTxs, len(b.txs))
		sumTx += len(b.txs)
		fat, final := finAt[i]
		if !final {
			continue // not finalized: excluded
		}
		for _, id := range b.txs {
			t, own := sent[id]
			if !own {
				rep.ForeignTxs++
				continue
			}
			if counted[id] {
				rep.Duplicates++
				continue
			}
			counted[id] = true
			rep.Finalized++
			finLat = append(finLat, fat.Sub(t.sent).Milliseconds())
			if s, ok := w.seen[b.id]; ok {
				incLat = append(incLat, s.Sub(t.sent).Milliseconds())
			}
		}
	}
	rep.WindowSlots = int(winEnd.Sub(winStart) / (time.Duration(mf.SlotSeconds) * time.Second))
	secs := winEnd.Sub(winStart).Seconds()
	if secs > 0 {
		rep.TPS = float64(rep.Finalized) / secs
	}
	if rep.Blocks > 0 {
		rep.MeanBlockTxs = float64(sumTx) / float64(rep.Blocks)
	}
	slices.Sort(finLat)
	slices.Sort(incLat)
	rep.FinalLatency, rep.IncludeLatency = dist(finLat), dist(incLat)
	// Offered load, backlog and loss over transfers sent inside the window.
	finalizedAll := map[string]time.Time{}
	for i, b := range blocks {
		if at, ok := finAt[i]; ok {
			for _, id := range b.txs {
				finalizedAll[id] = at
			}
		}
	}
	inWin := 0
	for id, t := range sent {
		if t.sent.Before(winStart) {
			continue
		}
		inWin++
		at, ok := finalizedAll[id]
		if !ok {
			rep.Unfinalized++
		}
		if !ok || at.After(winEnd) {
			rep.Backlog++
		}
	}
	rep.SubmitRate = float64(inWin) / secs
	if attempts := float64(rep.Submitted + rep.SubmitErrors); attempts > 0 {
		rep.FailureRate = float64(rep.SubmitErrors+int64(rep.Unfinalized)) / attempts
	}
	fmt.Printf("bench: shard %d, %d members, target %.0f/s with %d accounts, window %s (%d blocks, heights %d..%d)\n",
		rep.Shard, rep.Members, rep.Rate, rep.Accounts, winEnd.Sub(winStart).Round(time.Second), rep.Blocks, rep.Heights[0], rep.Heights[1])
	fmt.Printf("offered %.1f/s; finalized %d own transfers = %.1f TPS; blocks mean %.0f max %d tx, %d without transactions, %d placeholders; duplicates %d\n",
		rep.SubmitRate, rep.Finalized, rep.TPS, rep.MeanBlockTxs, rep.MaxBlockTxs, rep.ZeroTxBlocks, rep.PlaceholderBlocks, rep.Duplicates)
	fmt.Printf("latency ms: inclusion p50 %d p95 %d p99 %d; finality p50 %d p95 %d p99 %d max %d\n",
		rep.IncludeLatency.P50, rep.IncludeLatency.P95, rep.IncludeLatency.P99, rep.FinalLatency.P50, rep.FinalLatency.P95, rep.FinalLatency.P99, rep.FinalLatency.Max)
	fmt.Printf("backlog at window end %d, unfinalized after settle %d, submit errors %d, failure rate %.4f\n", rep.Backlog, rep.Unfinalized, rep.SubmitErrors, rep.FailureRate)
	if *out != "" {
		b, _ := json.MarshalIndent(rep, "", "  ")
		if e = os.WriteFile(*out, b, 0o644); e != nil {
			return e
		}
	}
	if *minTPS > 0 && rep.TPS < *minTPS {
		return fmt.Errorf("finalized TPS %.1f below %.0f", rep.TPS, *minTPS)
	}
	return nil
}

func benchSubmit(ctx context.Context, c nodeapi.Client, api string, data []byte) error {
	body, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(data)})
	req, _ := http.NewRequestWithContext(ctx, "POST", api+"/v1/transactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r, e := c.HTTP.Do(req)
	if e != nil {
		return e
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 512))
	r.Body.Close()
	if r.StatusCode != 202 && r.StatusCode != 200 {
		return fmt.Errorf("%d %s", r.StatusCode, b)
	}
	return nil
}

// benchParams rejects settings that would divide by zero, tick at a
// non-positive interval or leave an empty measurement window.
func benchParams(rate float64, accounts int, duration, warmup, settle time.Duration, nodes int) error {
	switch {
	case !(rate > 0) || math.IsInf(rate, 0):
		return fmt.Errorf("rate must be positive, got %v", rate)
	case accounts <= 0:
		return fmt.Errorf("no sending accounts (network has no funded test accounts?)")
	case nodes == 0:
		return fmt.Errorf("shard has no nodes")
	case warmup < 0 || settle < 0:
		return fmt.Errorf("warmup and settle must not be negative")
	case duration <= warmup:
		return fmt.Errorf("duration %s must exceed warmup %s", duration, warmup)
	case float64(time.Second)*float64(accounts)/rate < float64(time.Microsecond):
		return fmt.Errorf("rate %.0f/s over %d accounts needs a sub-microsecond tick", rate, accounts)
	}
	return nil
}

type benchBlock struct {
	placeholder bool
	height      uint64
	id          string
	at          time.Time
	txs         []string
}

// finalTimes maps the index of each final block of chain (ascending, one
// canonical branch) to when it was first known final: the earliest time a
// head finalized it or one of its descendants on this chain. A checkpoint is
// matched by block ID, so a finalized block of another branch at the same
// height marks nothing on this chain.
func finalTimes(chain []benchBlock, finalized map[string]time.Time) map[int]time.Time {
	out := map[int]time.Time{}
	var earliest time.Time
	for i := len(chain) - 1; i >= 0; i-- {
		if at, ok := finalized[chain[i].id]; ok && (earliest.IsZero() || at.Before(earliest)) {
			earliest = at
		}
		if !earliest.IsZero() {
			out[i] = earliest
		}
	}
	return out
}

// finWatch polls node heads round robin and records when each block was
// first seen as a head and when each finalized checkpoint (by block ID) was
// first named by a head. run returns once ctx ends, including any request in
// flight; read the maps only after it returned.
type finWatch struct {
	c         nodeapi.Client
	nodes     []workspace.NodeLayout
	seen      map[string]time.Time
	finalized map[string]time.Time
}

func newFinWatch(c nodeapi.Client, nodes []workspace.NodeLayout) *finWatch {
	return &finWatch{c: c, nodes: nodes, seen: map[string]time.Time{}, finalized: map[string]time.Time{}}
}

func (w *finWatch) run(ctx context.Context) {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for i := 0; ; i++ {
		var r nodeapi.HeadReply
		if w.c.Get(ctx, w.nodes[i%len(w.nodes)].API+"/v1/chain/head", &r) == nil {
			w.observe(r, time.Now())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (w *finWatch) observe(r nodeapi.HeadReply, now time.Time) {
	var env composed.Envelope
	if wirecodec.Unmarshal(r.Data, &env) != nil {
		return
	}
	if _, ok := w.seen[r.ID]; !ok {
		w.seen[r.ID] = now
	}
}
