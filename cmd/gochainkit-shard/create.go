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
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/internal/asset"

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
	var b struct{ Header struct{ Height uint64 } }
	if e = json.Unmarshal(raw, &b); e != nil {
		return 0, e
	}
	return b.Header.Height, nil
}

// postTx submits a signed account transaction to api and returns its ID.
func postTx(ctx context.Context, c client, api string, raw account.Transaction) (string, error) {
	data, e := json.Marshal(raw)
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
	var amount, fee asset.Flag
	f.Var(&amount, "amount", "amount to burn in smallest units or with the \"coin\" suffix (default: the platform create fee)")
	f.Var(&fee, "fee", "transaction fee in smallest units or with the \"coin\" suffix")
	faucetIndex := f.Int("account", -1, "root faucet account index (default: the last one)")
	provision := f.Bool("provision", true, "create missing member directories and keys (existing ones are reused)")
	wait := f.Duration("wait", time.Minute, "wait for the root receipt (0: do not wait)")
	via := f.Uint64("shard", account.RootShard, "chain the request is signed for and submitted to; only the root (1) accepts it (others: negative tests)")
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
	req := account.CreateShard{Parent: *parent, Right: *right}
	id, e := req.Child()
	if e != nil {
		return e
	}
	root := layout.shard(account.RootShard)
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
		req.Members = append(req.Members, account.ShardMember{ID: member, Key: key.Bytes})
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
	tx := account.Transaction{Kind: account.KindCreateShard, Shard: account.ShardID(*via), Nonce: acct.Nonce + 1, Amount: amount.Amount, Fee: fee.Amount, Create: &req}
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
	got, ok := account.CreatedShard(rec)
	if !ok || got != id {
		return fmt.Errorf("root receipt %x does not register shard %d", rec, id)
	}
	fmt.Printf("shard %d registered on the root; run `gochainkit-shard expand` and restart all members before slot %d\n", id, req.Activation)
	return nil
}

func runExpand(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("expand", flag.ContinueOnError)
	network := f.String("network", "data/shardnet/network.json", "network.json from init")
	rootAPI := f.String("root", "", "root member API (default: the first root member of network.json)")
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
		r := layout.shard(account.RootShard)
		if r == nil || len(r.Nodes) == 0 {
			return fmt.Errorf("network.json has no root members")
		}
		*rootAPI = r.Nodes[0].API
	}
	regs, e := FetchRegistry(ctx, &http.Client{Timeout: 10 * time.Second}, *rootAPI)
	if e != nil {
		return e
	}
	grown, e := shard.Adopt(mf, regs)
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
	if e = writeConfigs(grown, layout, true); e != nil {
		return e
	}
	out, e := json.MarshalIndent(layout, "", "  ")
	if e != nil {
		return e
	}
	if e = os.WriteFile(*network, append(out, '\n'), 0o644); e != nil {
		return e
	}
	fmt.Printf("platform %s unchanged; shards %v (added %v); restart every member to apply\n", layout.PlatformID, grown.IDs(), added)
	return nil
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
