package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/shard"
)

// IsolationReport is the result of `gochainkit-shard isolation`: the
// multi-shard acceptance checks of shard 08 against a running network.
type IsolationReport struct {
	Platform string        `json:"platform"`
	Started  time.Time     `json:"started"`
	Stopped  []uint32      `json:"stoppedShards"`
	Shards   []ShardChecks `json:"shards"`
	Checks   []Check       `json:"checks"`
	Pass     bool          `json:"pass"`
}

// ShardChecks summarises one shard as seen through its members.
type ShardChecks struct {
	ID          uint32 `json:"id"`
	Network     string `json:"network"`
	Chain       string `json:"chain,omitempty"`
	Members     int    `json:"members"`
	Reachable   int    `json:"reachable"`
	HeightStart uint64 `json:"heightStart"`
	HeightEnd   uint64 `json:"heightEnd"`
	Databases   int    `json:"databases"`
}

type Check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail"`
}

type isolation struct {
	c       client
	mf      *shard.Manifest
	layout  Layout
	gateway string
	stopped map[uint32]bool
	rep     *IsolationReport
}

func (d *isolation) check(name string, pass bool, f string, a ...any) {
	c := Check{Name: name, Pass: pass, Detail: fmt.Sprintf(f, a...)}
	d.rep.Checks = append(d.rep.Checks, c)
	mark := "ok  "
	if !pass {
		mark = "FAIL"
	}
	fmt.Printf("%s %-28s %s\n", mark, name, c.Detail)
}

func runIsolation(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("isolation", flag.ContinueOnError)
	layoutPath := f.String("network", "data/shardnet/network.json", "network.json from init")
	gateway := f.String("gateway", "http://127.0.0.1:8000", "gochainkit-shard gateway URL")
	stoppedFlag := f.String("stopped", "", "comma-separated shards that are deliberately down")
	window := f.Duration("window", 10*time.Second, "observation window for independent block production")
	out := f.String("report", "", "write the JSON report here")
	if e := f.Parse(args); e != nil {
		return e
	}
	raw, e := os.ReadFile(*layoutPath)
	if e != nil {
		return e
	}
	d := &isolation{c: client{&http.Client{Timeout: 5 * time.Second}}, gateway: strings.TrimRight(*gateway, "/"), stopped: map[uint32]bool{}}
	if e = json.Unmarshal(raw, &d.layout); e != nil {
		return e
	}
	if d.mf, e = shard.Load(d.layout.Manifest); e != nil {
		return e
	}
	if d.mf.ShardCount < 2 {
		return fmt.Errorf("isolation needs at least 2 shards, platform has %d", d.mf.ShardCount)
	}
	d.rep = &IsolationReport{Platform: d.layout.PlatformID, Started: time.Now(), Stopped: []uint32{}}
	for _, s := range strings.Split(*stoppedFlag, ",") {
		if s == "" {
			continue
		}
		v, e := strconv.ParseUint(s, 10, 32)
		if e != nil || v >= uint64(d.mf.ShardCount) {
			return fmt.Errorf("bad --stopped %q", s)
		}
		d.stopped[uint32(v)] = true
		d.rep.Stopped = append(d.rep.Stopped, uint32(v))
	}
	d.run(ctx, *window)
	d.rep.Pass = !slices.ContainsFunc(d.rep.Checks, func(c Check) bool { return !c.Pass })
	if *out != "" {
		data, _ := json.MarshalIndent(d.rep, "", "  ")
		if e = os.WriteFile(*out, append(data, '\n'), 0o644); e != nil {
			return e
		}
	}
	if !d.rep.Pass {
		return fmt.Errorf("isolation checks failed")
	}
	fmt.Println("PASS")
	return nil
}

// heights reads every member's head height; unreachable members are absent.
func (d *isolation) heights(ctx context.Context, s uint32) map[string]uint64 {
	out := map[string]uint64{}
	for _, n := range d.layout.Shards[s].Nodes {
		if h, _, e := d.c.head(ctx, n.API); e == nil {
			out[n.Member] = h.Height
		}
	}
	return out
}

func maxHeight(m map[string]uint64) uint64 {
	var top uint64
	for _, h := range m {
		top = max(top, h)
	}
	return top
}

func (d *isolation) run(ctx context.Context, window time.Duration) {
	n := d.mf.ShardCount
	chains := map[string]uint32{}
	start := make([]map[string]uint64, n)
	for s := range n {
		sl := d.layout.Shards[s]
		sc := ShardChecks{ID: s, Network: d.mf.Network(s), Members: len(sl.Nodes)}
		dbs := map[string]bool{}
		for _, node := range sl.Nodes {
			dbs[node.Directory] = true
		}
		sc.Databases = len(dbs)
		// Every reachable member serves exactly its own shard's chain.
		wrong := 0
		for _, node := range sl.Nodes {
			chain, e := d.c.chain(ctx, node.API, sc.Network)
			if e != nil {
				if !strings.Contains(e.Error(), "serves network") {
					continue // down
				}
				wrong++
				continue
			}
			sc.Reachable++
			id := hex.EncodeToString([]byte(chain))
			if sc.Chain != "" && sc.Chain != id {
				wrong++
			}
			sc.Chain = id
		}
		if d.stopped[s] {
			d.check(fmt.Sprintf("shard %d down", s), sc.Reachable == 0, "%d/%d members reachable (deliberately stopped)", sc.Reachable, sc.Members)
		} else {
			d.check(fmt.Sprintf("shard %d identity", s), sc.Reachable == sc.Members && wrong == 0 && sc.Chain != "", "%d/%d members serve %s, chain %.16s…, %d mismatched", sc.Reachable, sc.Members, sc.Network, sc.Chain, wrong)
			if other, dup := chains[sc.Chain]; dup {
				d.check("distinct chains", false, "shards %d and %d share chain %s", other, s, sc.Chain)
			}
			chains[sc.Chain] = s
		}
		d.rep.Shards = append(d.rep.Shards, sc)
		start[s] = d.heights(ctx, s)
		d.rep.Shards[s].HeightStart = maxHeight(start[s])
	}
	dirs := map[string]uint32{}
	shared := 0
	for s := range n {
		for _, node := range d.layout.Shards[s].Nodes {
			if _, dup := dirs[node.Directory]; dup {
				shared++
			}
			dirs[node.Directory] = s
		}
	}
	d.check("separate data directories", shared == 0, "%d member directories (one chain.db each), %d shared", len(dirs), shared)
	d.checkGatewayList(ctx)
	d.checkMisdirected(ctx)
	d.checkRouting(ctx)

	// Independent production: live shards advance during the window,
	// stopped shards stay down.
	select {
	case <-ctx.Done():
		return
	case <-time.After(window):
	}
	for s := range n {
		end := d.heights(ctx, s)
		d.rep.Shards[s].HeightEnd = maxHeight(end)
		if d.stopped[s] {
			continue
		}
		lag := 0
		for _, h := range end {
			if h+2 < maxHeight(end) {
				lag++
			}
		}
		grew := maxHeight(end) > maxHeight(start[s])
		d.check(fmt.Sprintf("shard %d produces", s), grew && lag == 0 && len(end) == len(d.layout.Shards[s].Nodes),
			"height %d → %d in %s; %d/%d members within 2 blocks of the head", maxHeight(start[s]), maxHeight(end), window, len(end)-lag, len(d.layout.Shards[s].Nodes))
	}
}

func (d *isolation) checkGatewayList(ctx context.Context) {
	var list struct {
		Shards []ShardStatus `json:"shards"`
	}
	if e := d.c.get(ctx, d.gateway+"/v1/shards", &list); e != nil {
		d.check("gateway shard list", false, "%v", e)
		return
	}
	ok := len(list.Shards) == int(d.mf.ShardCount)
	var parts []string
	for _, st := range list.Shards {
		if st.Reachable == d.stopped[st.ID] {
			ok = false
		}
		parts = append(parts, fmt.Sprintf("%d:%v", st.ID, st.Reachable))
	}
	d.check("gateway shard list", ok, "reachable %s", strings.Join(parts, " "))
}

// funded returns a faucet account of shard s with its key and chain nonce.
type funded struct {
	key     ed25519.PrivateKey
	address assetcap.Address
	nonce   uint64
	chain   core.ID
}

func (d *isolation) funded(ctx context.Context, s uint32, api string) (*funded, error) {
	f := d.layout.Shards[s].Faucet
	if len(f.Accounts) == 0 {
		return nil, fmt.Errorf("shard %d has no test accounts", s)
	}
	a := f.Accounts[len(f.Accounts)-1] // probes start with the first accounts
	store, e := openStore(f.Keystore)
	if e != nil {
		return nil, e
	}
	raw, e := store.Get(ctx, keycap.ID(a.Key))
	if e != nil {
		return nil, e
	}
	out := &funded{key: ed25519.PrivateKey(raw)}
	b, e := hex.DecodeString(a.Address)
	if e != nil || len(b) != 32 {
		return nil, fmt.Errorf("bad faucet address %q", a.Address)
	}
	copy(out.address[:], b)
	var acct struct {
		Nonce uint64 `json:"nonce,string"`
	}
	if e = d.c.get(ctx, api+"/v1/accounts/"+a.Address, &acct); e != nil {
		return nil, e
	}
	out.nonce = acct.Nonce
	out.chain, e = d.c.chain(ctx, api, d.mf.Network(s))
	return out, e
}

func (d *isolation) transfer(ctx context.Context, s uint32, f *funded, to assetcap.Address) (account.Transaction, []byte, error) {
	raw := account.Transaction{Kind: account.KindTransfer, Shard: s, Nonce: f.nonce + 1, To: to, Amount: 1}
	if e := raw.Sign(ctx, gcked.Key(f.key), f.chain); e != nil {
		return raw, nil, e
	}
	data, e := json.Marshal(raw)
	if e != nil {
		return raw, nil, e
	}
	body, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(data)})
	return raw, body, nil
}

func (d *isolation) post(ctx context.Context, url string, body []byte) (int, map[string]any, error) {
	req, e := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if e != nil {
		return 0, nil, e
	}
	req.Header.Set("Content-Type", "application/json")
	resp, e := d.c.http.Do(req)
	if e != nil {
		return 0, nil, e
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out, nil
}

func (d *isolation) status(ctx context.Context, url string) (int, map[string]any) {
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	resp, e := d.c.http.Do(req)
	if e != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out)
	return resp.StatusCode, out
}

func (d *isolation) liveShards() []uint32 {
	var out []uint32
	for s := range d.mf.ShardCount {
		if !d.stopped[s] {
			out = append(out, s)
		}
	}
	return out
}

func expected(body map[string]any) any {
	if e, ok := body["error"].(map[string]any); ok {
		return e["expected"]
	}
	return nil
}

// checkMisdirected sends shard a's signed transfer and account query to a
// member of live shard b directly (no gateway): both must answer 421
// naming shard a, and nothing may enter shard b's pool.
func (d *isolation) checkMisdirected(ctx context.Context) {
	live := d.liveShards()
	if len(live) == 0 {
		return
	}
	b := live[0]
	a := (b + 1) % d.mf.ShardCount
	nodeB := d.layout.Shards[b].Nodes[0].API
	apiA := ""
	if !d.stopped[a] {
		apiA = d.layout.Shards[a].Nodes[0].API
	}
	var acct funded
	if apiA != "" {
		f, e := d.funded(ctx, a, apiA)
		if e != nil {
			d.check("misdirected transfer", false, "%v", e)
			return
		}
		acct = *f
		defer clear(f.key)
	} else {
		// Shard a is down: its account and chain cannot be read, so sign
		// with a fresh key whose home is a; routing is checked before the
		// signature, so the answer must still be 421.
		for i := 0; ; i++ {
			seed := make([]byte, 32)
			seed[0], seed[1] = byte(i), byte(i>>8)
			k := ed25519.NewKeyFromSeed(seed)
			if addr := (account.Transaction{PublicKey: k[32:]}).Sender(); d.mf.Home(addr) == a {
				acct = funded{key: k, address: addr, chain: "unknown"}
				break
			}
		}
	}
	var to assetcap.Address
	for i := uint64(1); ; i++ {
		to[7], to[6] = byte(i), byte(i>>8)
		if d.mf.Home(to) == a {
			break
		}
	}
	_, body, e := d.transfer(ctx, a, &acct, to)
	if e != nil {
		d.check("misdirected transfer", false, "%v", e)
		return
	}
	status, out, e := d.post(ctx, nodeB+"/v1/transactions", body)
	d.check("misdirected transfer", e == nil && status == 421 && expected(out) == float64(a),
		"shard %d tx to shard %d member: %d %v (want 421 expected=%d)", a, b, status, out, a)
	status, out = d.status(ctx, nodeB+"/v1/accounts/"+hex.EncodeToString(acct.address[:]))
	d.check("misdirected account query", status == 421 && expected(out) == float64(a),
		"shard %d account on shard %d member: %d %v", a, b, status, out)
	// Replay: the same signed bytes with Shard rewritten to b fail on b
	// (sender home mismatch / signature under b's domain).
	var raw account.Transaction
	_ = json.Unmarshal(mustData(body), &raw)
	raw.Shard = b
	data, _ := json.Marshal(raw)
	replay, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(data)})
	status, out, e = d.post(ctx, nodeB+"/v1/transactions", replay)
	d.check("cross-shard replay", e == nil && status >= 400 && status < 500 && status != 421,
		"shard %d tx relabelled Shard=%d: %d %v", a, b, status, out)
}

func mustData(body []byte) []byte {
	var in struct{ Data string }
	_ = json.Unmarshal(body, &in)
	b, _ := base64.StdEncoding.DecodeString(in.Data)
	return b
}

// checkRouting submits one in-shard transfer per live shard through the
// gateway and waits until each is confirmed and visible per shard.
func (d *isolation) checkRouting(ctx context.Context) {
	for _, s := range d.liveShards() {
		api := d.layout.Shards[s].Nodes[0].API
		f, e := d.funded(ctx, s, api)
		if e != nil {
			d.check(fmt.Sprintf("shard %d routed transfer", s), false, "%v", e)
			continue
		}
		var to assetcap.Address
		to[31] = 0x08
		for i := uint64(1); ; i++ {
			to[7], to[6] = byte(i), byte(i>>8)
			if d.mf.Home(to) == s {
				break
			}
		}
		before, _ := d.balance(ctx, to)
		_, body, e := d.transfer(ctx, s, f, to)
		clear(f.key)
		if e != nil {
			d.check(fmt.Sprintf("shard %d routed transfer", s), false, "%v", e)
			continue
		}
		status, out, e := d.post(ctx, d.gateway+"/v1/transactions", body)
		if e != nil || (status != 202 && status != 200) {
			d.check(fmt.Sprintf("shard %d routed transfer", s), false, "submit %d %v %v", status, out, e)
			continue
		}
		id, _ := out["id"].(string)
		began := time.Now()
		confirmed := false
		var where any
		for time.Since(began) < 30*time.Second && ctx.Err() == nil {
			// Receipts exist only once the transaction is in a committed block.
			st, tx := d.status(ctx, d.gateway+"/v1/shards/"+strconv.FormatUint(uint64(s), 10)+"/receipts/"+id)
			if st == 200 {
				confirmed, where = true, tx["blockId"]
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		after, _ := d.balance(ctx, to)
		st, _ := d.status(ctx, d.gateway+"/v1/transactions/"+id)
		d.check(fmt.Sprintf("shard %d routed transfer", s), confirmed && after == before+1 && st == 200,
			"tx %.16s… confirmed in block %.16v… after %s; recipient %d → %d; lookup without shard %d", id, where, time.Since(began).Round(100*time.Millisecond), before, after, st)
	}
}

func (d *isolation) balance(ctx context.Context, a assetcap.Address) (uint64, error) {
	var acct struct {
		Balance uint64 `json:"balance,string"`
	}
	e := d.c.get(ctx, d.gateway+"/v1/accounts/"+hex.EncodeToString(a[:]), &acct)
	return acct.Balance, e
}
