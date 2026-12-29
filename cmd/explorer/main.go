package main

import (
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"os"

	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

var gateway = "http://host.docker.internal:31900/v1/shards"

var client = http.Client{Timeout: 3 * time.Second}

type shardKey struct{}

func selectedShard(r *http.Request) (string, bool) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", false
	}
	if !values.Has("shard") {
		return "1", true
	}
	id := values.Get("shard")
	n, err := strconv.ParseUint(id, 10, 64)
	return id, len(values["shard"]) == 1 && err == nil && n > 0 && strconv.FormatUint(n, 10) == id
}

func prefix(ctx context.Context) string {
	id, _ := ctx.Value(shardKey{}).(string)
	if id == "" {
		id = "1"
	}
	return gateway + "/" + id + "/"
}

// Navigation is optional. Never fall back to a different shard on a failed read.
func shardIDs(ctx context.Context) []string {
	var list struct{ Shards []struct{ ID uint64 } }
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if fetch(ctx, gateway, &list) != nil {
		return nil
	}
	var ids []string
	for _, s := range list.Shards {
		if s.ID > 0 {
			ids = append(ids, strconv.FormatUint(s.ID, 10))
		}
	}
	return ids
}

func get(ctx context.Context, path string, out any) error {
	return fetch(ctx, prefix(ctx)+path, out)
}
func fetch(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("gateway %d", res.StatusCode)
	}
	return json.NewDecoder(res.Body).Decode(out)
}

type wire struct {
	ID, BlockID, Status string
	Data                []byte
}

func money(a asset.Amount) string { return a.Coins() + " GCK（" + a.String() + " 最小单位）" }

type tx struct {
	Kind, Signature, ID, From, To, Amount, Fee, Status string
	Height                                             uint64
}
type block struct {
	ID, Parent, Producer string
	Height               uint64
	Txs                  []tx
}

func decode(w wire) (block, error) {
	var raw struct {
		Header       composed.ShardHeader
		Signature    []byte
		Transactions [][]byte
	}
	if err := wirecodec.Unmarshal(w.Data, &raw); err != nil {
		return block{}, err
	}
	h := raw.Header
	b := block{ID: w.ID, Parent: hex.EncodeToString(h.ParentHash), Height: h.Height, Producer: "未知"}
	if h.ProducerIndex != nil {
		b.Producer = fmt.Sprint(*h.ProducerIndex)
	}
	for _, d := range raw.Transactions {
		var a account.Transaction
		if err := wirecodec.Unmarshal(d, &a); err != nil {
			return block{}, err
		}
		v, err := account.Wrap(a, core.ID(h.ChainID))
		if err != nil {
			return block{}, err
		}
		from := a.Sender()
		t := tx{ID: hex.EncodeToString([]byte(v.ID())), From: hex.EncodeToString(from[:]), Height: h.Height, Amount: "未知", Fee: "未知", Status: "未知"}
		t.Signature = "未知"
		switch len(a.PublicKey) {
		case 65:
			t.Signature = "SPC ES256"
		case 32:
			t.Signature = "Ed25519"
		}
		if amount, e := a.TransferAmount(); e == nil && len(a.Args) >= 32 {
			t.To = hex.EncodeToString(a.Args[:32])
			t.Amount = money(amount)
		}
		switch {
		case a.IsPublish():
			t.Kind = "Go 源码"
		case a.IsDeploy():
			t.Kind = "合约包"
		}
		b.Txs = append(b.Txs, t)
	}
	return b, nil
}

// Cache only immutable responses by hash. Each walk starts from a fresh head.
var cache struct {
	sync.Mutex
	blocks map[string]block
}

func read(ctx context.Context, id string) (block, error) {
	path := "chain/head"
	if id != "" {
		cache.Lock()
		b, ok := cache.blocks[prefix(ctx)+id]
		cache.Unlock()
		if ok {
			return b, nil
		}
		path = "blocks/" + id
	}
	var w wire
	if err := get(ctx, path, &w); err != nil {
		return block{}, err
	}
	if id != "" && w.ID != id {
		return block{}, fmt.Errorf("block mismatch")
	}
	b, err := decode(w)
	if err == nil {
		cache.Lock()
		if cache.blocks == nil || len(cache.blocks) >= 8192 {
			cache.blocks = map[string]block{}
		}
		cache.blocks[prefix(ctx)+b.ID] = b
		cache.Unlock()
	}
	return b, err
}

type page struct {
	Shard                                 string
	IDs                                   []string
	Title, Error, Address, Balance, Nonce string
	Head, Low                             uint64
	Blocks                                []block
	Txs                                   []tx
	Block                                 *block
	Tx                                    *tx
	Partial                               bool
}

func detail(ctx context.Context, id string) (page, error) {
	var w wire
	if e := get(ctx, "transactions/"+id, &w); e != nil {
		return page{}, e
	}
	if w.BlockID == "" {
		return page{}, fmt.Errorf("no block")
	}
	b, e := read(ctx, w.BlockID)
	if e != nil {
		return page{}, e
	}
	for _, t := range b.Txs {
		if t.ID == id {
			var receipt wire
			if get(ctx, "receipts/"+id, &receipt) == nil && receipt.ID == id && receipt.BlockID == b.ID {
				if result, err := account.DecodeReceipt(receipt.Data); err == nil {
					t.Status = result.Status
					t.Fee = money(result.Fee)
				}
			}
			return page{Title: "交易详情", Tx: &t, Block: &b}, nil
		}
	}
	return page{}, fmt.Errorf("transaction mismatch")
}
func load(ctx context.Context, kind, q string) page {
	bad := page{Title: "查询失败", Error: "请检查输入或网关。交易需已入块，高度限最近 512 块。"}
	var height uint64
	if kind == "search" || kind == "block" || kind == "address" || kind == "tx" {
		if data, e := hex.DecodeString(q); e == nil && len(data) == 32 {
			if kind == "search" || kind == "tx" {
				p, e := detail(ctx, q)
				if e == nil {
					return p
				}
				if kind == "tx" || e.Error() != "gateway 404" {
					return bad
				}
			}
			if kind != "address" {
				b, e := read(ctx, q)
				if e == nil {
					return page{Title: "区块详情", Block: &b, Txs: b.Txs}
				}
				if kind == "block" || e.Error() != "gateway 404" {
					return bad
				}
			}
			kind = "address"
		} else {
			if kind != "search" && kind != "block" {
				return bad
			}
			var err error
			height, err = strconv.ParseUint(q, 10, 64)
			if err != nil {
				return bad
			}
			kind = "height"
		}
	} else if kind != "" {
		return bad
	}
	b, e := read(ctx, "")
	if e != nil {
		return bad
	}
	p := page{Title: "链上概览", Head: b.Height}
	if kind == "address" {
		p.Title = "地址详情"
		p.Address = q
		var state struct {
			Balance *asset.Amount
			Nonce   string
		}
		if get(ctx, "accounts/"+q, &state) != nil || state.Balance == nil {
			return bad
		}
		p.Balance, p.Nonce = money(*state.Balance), state.Nonce
	}
	if kind == "height" && (height > b.Height || b.Height-height >= 512) {
		return bad
	}
	limit := 512
	if kind == "address" {
		limit = 4096
	}
	for i := 0; i < limit; i++ {
		p.Low = b.Height
		if kind == "height" && b.Height == height {
			return page{Title: "区块详情", Block: &b, Txs: b.Txs}
		}
		if i < 8 && kind == "" {
			p.Blocks = append(p.Blocks, b)
		}
		for _, t := range b.Txs {
			if kind == "" || t.From == p.Address || t.To == p.Address {
				p.Txs = append(p.Txs, t)
			}
		}
		if b.Height <= 1 || i == limit-1 {
			break
		}
		b, e = read(ctx, b.Parent)
		if e != nil {
			p.Partial = true
			break
		}
	}
	if kind == "height" {
		return bad
	}
	return p
}

//go:embed index.html
var html string
var view = template.Must(template.New("page").Parse(html))

func serve(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	id, ok := selectedShard(r)
	if !ok {
		http.Error(w, "invalid shard", 400)
		return
	}
	ctx = context.WithValue(ctx, shardKey{}, id)
	kind, q, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if kind == "search" {
		q = r.URL.Query().Get("q")
	}
	p := load(ctx, kind, strings.ToLower(strings.TrimSpace(q)))
	p.Shard = id
	if p.Error == "" {
		p.IDs = shardIDs(ctx)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if p.Error != "" {
		w.WriteHeader(404)
	}
	if err := view.Execute(w, p); err != nil {
		log.Print(err)
	}
}
func main() {
	if base := os.Getenv("GCK_GATEWAY"); base != "" {
		gateway = strings.TrimRight(base, "/") + "/v1/shards"
	}
	addr := os.Getenv("GCK_LISTEN")
	if addr == "" {
		addr = ":8080"
	}
	http.HandleFunc("GET /contracts", contracts)
	http.HandleFunc("POST /contracts", contracts)
	http.HandleFunc("GET /", serve)
	log.Fatal((&http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second}).ListenAndServe())
}
