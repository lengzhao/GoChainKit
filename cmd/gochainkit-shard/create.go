package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/protocol/composed"

	"github.com/lengzhao/GoChainKit/model/system"

	"github.com/lengzhao/GoChainKit/cmd/amountcli"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	keycap "github.com/lengzhao/GoChainKit/cap/keystore"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/shard"
)

// Dynamic shard creation on a local network (2026-12-16-architecture.md §4):
//
//	create  provisions the new shard's member directories (keys only) and
//	        submits a root management request naming them;
//	registry/expand adopt the root's registrations: expand also adds the new
//	        members to network.json and rewrites every member's graph, after
//	        which all members restart before the activation slot.
//
// Existing chains keep their genesis, signing domain and transaction IDs:
// only the topology (manifest shard list, neighbor endpoints) changes.

func loadLayout(path string) (*Layout, *shard.Manifest, error) {
	raw, e := os.ReadFile(path)
	if e != nil {
		return nil, nil, e
	}
	var l Layout
	if e = json.Unmarshal(raw, &l); e != nil {
		return nil, nil, e
	}
	mf, e := shard.Load(l.Manifest)
	if e != nil {
		return nil, nil, e
	}
	if shard.PlatformHex(mf) != l.PlatformID {
		return nil, nil, fmt.Errorf("network.json platform %s differs from %s", l.PlatformID, l.Manifest)
	}
	return &l, mf, nil
}

func (l *Layout) shard(id uint64) *ShardLayout {
	for i := range l.Shards {
		if l.Shards[i].ID == id {
			return &l.Shards[i]
		}
	}
	return nil
}

// rootHead returns the root head height from a member API.
func rootHead(ctx context.Context, c client, api string) (uint64, error) {
	var head struct {
		Data string `json:"data"`
	}
	if e := c.get(ctx, api+"/v1/chain/head", &head); e != nil {
		return 0, e
	}
	raw, e := base64.StdEncoding.DecodeString(head.Data)
	if e != nil {
		return 0, e
	}
	var b composed.Envelope
	if e = wirecodec.Unmarshal(raw, &b); e != nil {
		return 0, e
	}
	return b.Header.Height, nil
}

// postTx submits a signed account transaction to api and returns its ID.
func postTx(ctx context.Context, c client, api string, raw account.Transaction) (string, error) {
	data, e := wirecodec.Marshal(raw)
	if e != nil {
		return "", e
	}
	body, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(data)})
	req, _ := http.NewRequestWithContext(ctx, "POST", api+"/v1/transactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r, e := c.http.Do(req)
	if e != nil {
		return "", e
	}
	defer r.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
	if r.StatusCode != 202 && r.StatusCode != 200 {
		return "", fmt.Errorf("submit: %d %s", r.StatusCode, out)
	}
	var id struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(out, &id)
	return id.ID, nil
}

// waitReceipt waits for transaction id on api and returns its receipt data.
func waitReceipt(ctx context.Context, c client, api, id string, timeout time.Duration) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	for {
		var rec struct {
			Data string `json:"data"`
		}
		if e := c.get(ctx, api+"/v1/receipts/"+id, &rec); e == nil {
			return base64.StdEncoding.DecodeString(rec.Data)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("transaction %s not included within %s", id, timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func runCreate(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("create", flag.ContinueOnError)
	network := f.String("network", "data/shardnet/network.json", "network.json from init")
	parent := f.Uint64("parent", 1, "active parent shard")
	right := f.Bool("right", false, "create the right child 2·parent+1 (default left 2·parent)")
	extra := f.Uint64("extra-slots", 0, "activation slots beyond the minimum notice")
	activation := f.Uint64("activation", 0, "explicit activation slot (default: root head + 1 + publicity + extra)")
	var amount, fee amountcli.Flag
	f.Var(&amount, "amount", "amount to burn in smallest units or with the \"coin\" suffix (default: the platform create fee)")
	f.Var(&fee, "fee", "transaction fee in smallest units or with the \"coin\" suffix")
	faucetIndex := f.Int("account", -1, "root faucet account index (default: the last one)")
	provision := f.Bool("provision", true, "create missing member directories and keys (existing ones are reused)")
	wait := f.Duration("wait", time.Minute, "wait for the root receipt (0: do not wait)")
	via := f.Uint64("shard", system.RootShard, "chain the request is signed for and submitted to; only the root (1) accepts it (others: negative tests)")
	if e := f.Parse(args); e != nil {
		return e
	}
	if e := requirePassword(ctx); e != nil {
		return e
	}
	layout, mf, e := loadLayout(*network)
	if e != nil {
		return e
	}
	req := system.CreateShard{Parent: *parent, Right: *right}
	id, e := req.Child()
	if e != nil {
		return e
	}
	root := layout.shard(system.RootShard)
	if root == nil || len(root.Nodes) == 0 || len(root.Faucet.Accounts) == 0 {
		return fmt.Errorf("network.json has no root shard with funded accounts")
	}
	signer := layout.shard(*via)
	if signer == nil || len(signer.Nodes) == 0 || len(signer.Faucet.Accounts) == 0 {
		return fmt.Errorf("network.json has no shard %d with funded accounts", *via)
	}
	c := client{http: &http.Client{Timeout: 5 * time.Second}}
	api := root.Nodes[0].API
	// New members: s<ID>-vNN under nodes/, keys generated here; their public
	// keys enter the request, so the shard's genesis is fixed by the root.
	nodes := filepath.Dir(root.Nodes[0].Directory)
	for i := range len(mf.Shards[0].Members) {
		member := fmt.Sprintf("s%d-v%02d", id, i)
		dir := filepath.Join(nodes, member)
		create := false
		if _, err := os.Stat(dir); os.IsNotExist(err) && *provision {
			if e = newDir(dir); e != nil {
				return fmt.Errorf("%s: %w", member, e)
			}
			create = true
		}
		key, _, e := identityOf(ctx, dir, create)
		if e != nil {
			return fmt.Errorf("%s: %w", member, e)
		}
		req.Members = append(req.Members, shardcap.ShardMember{ID: member, Key: key.Bytes})
	}
	req.Activation = *activation
	if req.Activation == 0 {
		h, e := rootHead(ctx, c, api)
		if e != nil {
			return e
		}
		req.Activation = h + 1 + mf.Management.PublicitySlots + *extra
	}
	if amount.IsZero() {
		amount.Amount = mf.Management.CreateFee
		if mf.Management.Governor != (shard.HexAddress{}) {
			var current struct {
				Result assetcap.Amount `json:"result"`
			}
			if e = c.get(ctx, fmt.Sprintf("%s/v1/system/%x/GetCreateFee", api, system.ShardManager.Address()), &current); e != nil {
				return e
			}
			if current.Result.IsZero() || amount.Amount.Less(current.Result) {
				return fmt.Errorf("current creation fee is %s, specify --amount explicitly", current.Result)
			}
			amount.Amount = current.Result
		}
	}
	idx := *faucetIndex
	if idx < 0 {
		idx = len(signer.Faucet.Accounts) - 1
	}
	if idx >= len(signer.Faucet.Accounts) {
		return fmt.Errorf("shard %d faucet has %d accounts", *via, len(signer.Faucet.Accounts))
	}
	fa := signer.Faucet.Accounts[idx]
	api = signer.Nodes[0].API
	store, e := openStore(signer.Faucet.Keystore)
	if e != nil {
		return e
	}
	keyRaw, e := store.Get(ctx, keycap.ID(fa.Key))
	if e != nil {
		return e
	}
	key := ed25519.PrivateKey(keyRaw)
	var acct struct {
		Nonce uint64 `json:"nonce,string"`
	}
	if e = c.get(ctx, api+"/v1/accounts/"+fa.Address, &acct); e != nil {
		return e
	}
	chain, e := c.chain(ctx, api, mf.Network(*via))
	if e != nil {
		return e
	}
	call, e := system.ShardManager.Call("CreateShard", system.CreatePayload{ID: id, Activation: req.Activation, Members: req.Members, Burn: amount.Amount})
	if e != nil {
		return e
	}
	tx, e := account.NewCall(account.ShardID(*via), acct.Nonce+1, fee.Amount, call)
	if e != nil {
		return e
	}
	if e = tx.Sign(ctx, gcked.Key(key), chain); e != nil {
		return e
	}
	txID, e := postTx(ctx, c, api, tx)
	if e != nil {
		return e
	}
	fmt.Printf("shard %d: requested child of %d, activation slot %d, tx %s\n", id, *parent, req.Activation, txID)
	if *wait == 0 {
		return nil
	}
	rec, e := waitReceipt(ctx, c, api, txID, *wait)
	if e != nil {
		return e
	}
	got, ok := system.CreatedShard(rec)
	if !ok || got != id {
		return fmt.Errorf("root receipt %x does not register shard %d", rec, id)
	}
	fmt.Printf("shard %d registered on the root; running full nodes adopt it once the root block is final and start it at slot %d; run `gochainkit-shard expand` to configure its members\n", id, req.Activation)
	return nil
}

func runExpand(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("expand", flag.ContinueOnError)
	network := f.String("network", "data/shardnet/network.json", "network.json from init")
	rootAPI := f.String("root", "", "root member API (default: the first root member of network.json)")
	wait := f.Duration("wait", 2*time.Minute, "wait this long for the root node to adopt every registration from a finalized root block")
	rewrite := f.Bool("rewrite", false, "rewrite every member's config (needed only by full nodes without expansion ports, which must then restart)")
	if e := f.Parse(args); e != nil {
		return e
	}
	if e := requirePassword(ctx); e != nil {
		return e
	}
	layout, mf, e := loadLayout(*network)
	if e != nil {
		return e
	}
	if *rootAPI == "" {
		r := layout.shard(system.RootShard)
		if r == nil || len(r.Nodes) == 0 {
			return fmt.Errorf("network.json has no root members")
		}
		*rootAPI = r.Nodes[0].API
	}
	c := &http.Client{Timeout: 10 * time.Second}
	regs, e := FetchRegistry(ctx, c, *rootAPI)
	if e != nil {
		return e
	}
	// Adopt only what the running node adopted from finalized root blocks,
	// in the node's registration order (the expansion port offsets).
	view, e := waitAdopted(ctx, c, *rootAPI, regs, *wait)
	if e != nil {
		return e
	}
	order := adoptedOrder(view)
	var adopted []shardcap.Registration
	for _, r := range regs {
		if slices.Contains(order, r.ID) {
			adopted = append(adopted, r)
		}
	}
	grown, e := shard.Adopt(mf, adopted)
	if e != nil {
		return e
	}
	if shard.PlatformHex(grown) != layout.PlatformID {
		return fmt.Errorf("adopting registrations changed the platform ID")
	}
	p2pBase, apiBase, host, e := portBases(layout)
	if e != nil {
		return e
	}
	nodes := filepath.Dir(layout.Shards[0].Nodes[0].Directory)
	var added []uint64
	for _, s := range grown.Shards {
		if layout.shard(s.ID) != nil {
			continue
		}
		sl := ShardLayout{ID: s.ID}
		slotIndex := len(layout.Shards)
		for i, m := range s.Members {
			dir := filepath.Join(nodes, m.ID)
			key, pid, e := identityOf(ctx, dir, false)
			if e != nil {
				return fmt.Errorf("%s: member directory from `create` required: %w", m.ID, e)
			}
			if !bytes.Equal(key.Bytes, m.Key.Bytes) {
				return fmt.Errorf("%s: keystore does not match the registered key", m.ID)
			}
			port := 100*slotIndex + i
			sl.Nodes = append(sl.Nodes, NodeLayout{Member: m.ID, PeerID: pid, Directory: dir, Config: filepath.Join(dir, "node.yaml"),
				P2P: fmt.Sprintf("/ip4/%s/tcp/%d", host, p2pBase+port), API: fmt.Sprintf("http://%s:%d", host, apiBase+port)})
		}
		// Running full nodes already execute the new shard on their
		// expansion ports + its registration ordinal.
		k := slices.Index(order, s.ID)
		var legacy []string
		for si := range layout.Shards {
			for ni := range layout.Shards[si].Nodes {
				n := &layout.Shards[si].Nodes[ni]
				if n.Verify != shard.VerifyFull {
					continue
				}
				if n.Expand == nil {
					legacy = append(legacy, n.Member)
					continue
				}
				p2p, e := offsetPort(n.Expand.P2P, k)
				if e != nil {
					return e
				}
				api, e := offsetPort(n.Expand.API, k)
				if e != nil {
					return e
				}
				n.Follow = append(n.Follow, FollowLayout{Shard: s.ID, P2P: p2p, API: api})
				slices.SortFunc(n.Follow, func(a, b FollowLayout) int { return cmp.Compare(a.Shard, b.Shard) })
			}
		}
		if len(legacy) > 0 && !*rewrite {
			return fmt.Errorf("full nodes %v have no expansion ports: rerun with --rewrite and restart them", legacy)
		}
		layout.Shards = append(layout.Shards, sl)
		added = append(added, s.ID)
	}
	slices.SortFunc(layout.Shards, func(a, b ShardLayout) int { return cmp.Compare(a.ID, b.ID) })
	data, e := grown.Marshal()
	if e != nil {
		return e
	}
	if old, e := os.ReadFile(layout.Manifest); e == nil {
		if e = os.WriteFile(layout.Manifest+"."+strconv.FormatInt(time.Now().Unix(), 10), old, 0o644); e != nil {
			return e
		}
	}
	if e = os.WriteFile(layout.Manifest, data, 0o644); e != nil {
		return e
	}
	mode := writeMissing
	if *rewrite {
		mode = writeAll
	}
	if e = writeConfigs(grown, layout, mode); e != nil {
		return e
	}
	out, e := json.MarshalIndent(layout, "", "  ")
	if e != nil {
		return e
	}
	if e = os.WriteFile(*network, append(out, '\n'), 0o644); e != nil {
		return e
	}
	if *rewrite {
		fmt.Printf("platform %s unchanged; shards %v (added %v); every config rewritten: restart members without expansion ports\n", layout.PlatformID, grown.IDs(), added)
	} else {
		fmt.Printf("platform %s unchanged; shards %v (added %v); running nodes adopted them already, start the new members\n", layout.PlatformID, grown.IDs(), added)
	}
	return nil
}

// FetchTopology reads a node's adopted topology (GET /v1/shards/topology).
func FetchTopology(ctx context.Context, c *http.Client, api string) (shard.TopologyView, error) {
	var v shard.TopologyView
	req, e := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(api, "/")+"/v1/shards/topology", nil)
	if e != nil {
		return v, e
	}
	rep, e := c.Do(req)
	if e != nil {
		return v, e
	}
	defer rep.Body.Close()
	body, e := io.ReadAll(io.LimitReader(rep.Body, 8<<20))
	if e != nil {
		return v, e
	}
	if rep.StatusCode != http.StatusOK {
		return v, fmt.Errorf("%s: topology %d: %s", api, rep.StatusCode, body)
	}
	return v, json.Unmarshal(body, &v)
}

// waitAdopted waits until the node at api adopted every registration.
func waitAdopted(ctx context.Context, c *http.Client, api string, regs []shardcap.Registration, wait time.Duration) (shard.TopologyView, error) {
	deadline := time.Now().Add(wait)
	for {
		v, e := FetchTopology(ctx, c, api)
		if e == nil {
			order := adoptedOrder(v)
			missing := []uint64{}
			for _, r := range regs {
				if !slices.Contains(order, r.ID) {
					missing = append(missing, r.ID)
				}
			}
			if len(missing) == 0 {
				return v, nil
			}
			e = fmt.Errorf("shards %v not adopted yet (root final %d)", missing, v.RootFinal)
		}
		if time.Now().After(deadline) {
			return v, e
		}
		select {
		case <-ctx.Done():
			return v, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// adoptedOrder lists the created shards of v in registration order.
func adoptedOrder(v shard.TopologyView) []uint64 {
	var regs []shard.TopologyShard
	for _, s := range v.Shards {
		if s.Registered != nil {
			regs = append(regs, s)
		}
	}
	slices.SortFunc(regs, func(a, b shard.TopologyShard) int {
		return cmp.Or(cmp.Compare(*a.Registered, *b.Registered), cmp.Compare(a.ID, b.ID))
	})
	out := make([]uint64, len(regs))
	for i, s := range regs {
		out[i] = s.ID
	}
	return out
}

// offsetPort adds k to the port of /ip4/<host>/tcp/<port> or
// http://<host>:<port>.
func offsetPort(a string, k int) (string, error) {
	if strings.HasPrefix(a, "/") {
		parts := strings.Split(a, "/")
		if len(parts) < 5 {
			return "", fmt.Errorf("address %q", a)
		}
		p, e := strconv.Atoi(parts[4])
		if e != nil {
			return "", e
		}
		parts[4] = strconv.Itoa(p + k)
		return strings.Join(parts, "/"), nil
	}
	i := strings.LastIndex(a, ":")
	p, e := strconv.Atoi(a[i+1:])
	if i < 0 || e != nil {
		return "", fmt.Errorf("address %q", a)
	}
	return a[:i+1] + strconv.Itoa(p+k), nil
}

// portBases recovers init's port bases from shard 1 member 0.
func portBases(l *Layout) (p2p, api int, host string, e error) {
	if len(l.Shards) == 0 || len(l.Shards[0].Nodes) == 0 {
		return 0, 0, "", fmt.Errorf("network.json has no members")
	}
	n := l.Shards[0].Nodes[0]
	parts := strings.Split(n.P2P, "/") // /ip4/<host>/tcp/<port>
	if len(parts) != 5 {
		return 0, 0, "", fmt.Errorf("unexpected p2p address %q", n.P2P)
	}
	host = parts[2]
	if p2p, e = strconv.Atoi(parts[4]); e != nil {
		return
	}
	i := strings.LastIndex(n.API, ":")
	api, e = strconv.Atoi(n.API[i+1:])
	return
}
