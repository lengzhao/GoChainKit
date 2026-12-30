package main

import (
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/client/httpapi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/indexer"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// Each server owns the caches for one gateway. A reader is bound to
// one validated shard for the duration of a request.
type explorer struct {
	api      httpapi.Client
	catalogs sync.Map
	history  historyReader
	cache    struct {
		sync.Mutex
		blocks map[string]block
	}
}

func newExplorer(base string) *explorer {
	return &explorer{api: httpapi.Client{BaseURL: base, HTTP: &http.Client{Timeout: 3 * time.Second}}}
}

type reader struct {
	*explorer
	path string
}

func (e *explorer) reader(id string) reader { return reader{e, "/" + id + "/"} }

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

// Navigation is optional. Never fall back to a different shard on a failed read.
func (e *explorer) shardIDs(ctx context.Context) []string {
	ids, _ := e.navigation(ctx, "")
	return ids
}
func (e *explorer) navigation(ctx context.Context, selected string) ([]string, bool) {
	var list struct {
		Shards []struct {
			ID         uint64
			DynamicFee bool
		}
	}
	var dynamic bool
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if e.api.Request(ctx, http.MethodGet, "", nil, &list) != nil {
		return nil, false
	}
	var ids []string
	for _, s := range list.Shards {
		if s.ID > 0 {
			id := strconv.FormatUint(s.ID, 10)
			ids = append(ids, id)
			if id == selected {
				dynamic = s.DynamicFee
			}
		}
	}
	return ids, dynamic
}

func (rd reader) get(ctx context.Context, path string, out any) error {
	return rd.api.Request(ctx, http.MethodGet, rd.path+path, nil, out)
}
func notFound(err error) bool {
	var api *httpapi.APIError
	return errors.As(err, &api) && api.Status == http.StatusNotFound
}

type wire struct {
	ID, BlockID, Status string
	Data                []byte
}

func money(a asset.Amount) string { return a.Coins() + " GCK（" + a.String() + " 最小单位）" }

type tx = indexer.Transaction
type block indexer.Block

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
	b := block{Chain: hex.EncodeToString(h.ChainID), ID: w.ID, Parent: hex.EncodeToString(h.ParentHash), Height: h.Height, Producer: "未知"}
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
		t := tx{Block: b.ID, Index: uint64(len(b.Txs)), Contract: hex.EncodeToString(a.Contract[:]), ID: hex.EncodeToString([]byte(v.ID())), From: hex.EncodeToString(from[:]), Height: h.Height, Amount: "未知", Fee: "未知", Status: "未知"}
		t.Signature = "未知"
		switch len(a.PublicKey) {
		case 65:
			t.Signature = "SPC ES256"
		case 32:
			t.Signature = "Ed25519"
		}
		if transfer, e := a.LocalTransfer(); e == nil {
			t.To = hex.EncodeToString(transfer.To[:])
			t.Amount = money(transfer.Amount)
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
func (rd reader) read(ctx context.Context, id string) (block, error) {
	path := "chain/head"
	if id != "" {
		rd.cache.Lock()
		b, ok := rd.cache.blocks[rd.path+id]
		rd.cache.Unlock()
		if ok {
			return b, nil
		}
		path = "blocks/" + id
	}
	var w wire
	if err := rd.get(ctx, path, &w); err != nil {
		return block{}, err
	}
	if id != "" && w.ID != id {
		return block{}, fmt.Errorf("block mismatch")
	}
	b, err := decode(w)
	if err == nil {
		rd.cache.Lock()
		if rd.cache.blocks == nil || len(rd.cache.blocks) >= 8192 {
			rd.cache.blocks = map[string]block{}
		}
		rd.cache.blocks[rd.path+b.ID] = b
		rd.cache.Unlock()
	}
	return b, err
}

// A page never includes a second copy of a block's transactions.
type blockSummary struct {
	ID, Producer string
	Height       uint64
	TxCount      int
}

func (b block) summary() *blockSummary {
	return &blockSummary{ID: b.ID, Producer: b.Producer, Height: b.Height, TxCount: len(b.Txs)}
}

func (rd reader) finality(ctx context.Context, id string, height uint64, block string) *gateway.Finality {
	shard, _ := strconv.ParseUint(id, 10, 64)
	client := gateway.Gateway{BaseURL: strings.TrimSuffix(rd.api.BaseURL, "/v1/shards"), HTTP: rd.api.HTTP}
	f, err := client.Finality(ctx, shard, height)
	if err != nil || f.Block != block {
		return nil
	}
	return &f
}

type page struct {
	Pricing                               *query.FeeView `json:",omitempty"`
	Finality                              *gateway.Finality
	headID                                string
	Indexed                               bool
	Next                                  string
	Shard                                 string
	IDs                                   []string
	Title, Error, Address, Balance, Nonce string
	Head, Low                             uint64
	Blocks                                []*blockSummary
	Txs                                   []tx
	Block                                 *blockSummary
	Tx                                    *tx
	Partial                               bool
}

func (rd reader) detail(ctx context.Context, id string) (page, error) {
	var w wire
	if e := rd.get(ctx, "transactions/"+id, &w); e != nil {
		return page{}, e
	}
	if w.BlockID == "" {
		return page{}, fmt.Errorf("no block")
	}
	b, e := rd.read(ctx, w.BlockID)
	if e != nil {
		return page{}, e
	}
	for _, t := range b.Txs {
		if t.ID == id {
			var receipt wire
			if rd.get(ctx, "receipts/"+id, &receipt) == nil && receipt.ID == id && receipt.BlockID == b.ID {
				if result, err := account.DecodeReceipt(receipt.Data); err == nil {
					t.Status = result.Status
					t.Fee = money(result.Fee)
				}
			}
			return page{Title: "交易详情", Tx: &t, Block: b.summary()}, nil
		}
	}
	return page{}, fmt.Errorf("transaction mismatch")
}
func (rd reader) load(ctx context.Context, kind, q, cursor string) page {
	bad := page{Title: "查询失败", Error: "请检查输入或网关。交易需已入块，历史数据可能仍在同步。"}
	var height uint64
	if kind == "search" || kind == "block" || kind == "address" || kind == "tx" {
		if data, e := hex.DecodeString(q); e == nil && len(data) == 32 {
			if rd.history != nil && kind != "address" {
				if result, ok := rd.indexedDetail(ctx, kind, q); ok {
					return result
				}
			}
			if kind == "search" || kind == "tx" {
				p, e := rd.detail(ctx, q)
				if e == nil {
					return p
				}
				if kind == "tx" || !notFound(e) {
					return bad
				}
			}
			if kind != "address" {
				b, e := rd.read(ctx, q)
				if e == nil {
					return page{Title: "区块详情", Block: b.summary(), Txs: b.Txs}
				}
				if kind == "block" || !notFound(e) {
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
	b, e := rd.read(ctx, "")
	if e != nil {
		return bad
	}
	p := page{Title: "链上概览", Head: b.Height, headID: b.ID}
	if kind == "address" {
		p.Title = "地址详情"
		p.Address = q
		var state struct {
			At, Address string
			Balance     *asset.Amount
			Nonce       string
		}
		if rd.checked(ctx, "accounts/"+q+"?at="+b.ID, &state) != nil || state.Balance == nil || state.At != b.ID || state.Address != q {
			return bad
		}
		p.Balance, p.Nonce = money(*state.Balance), state.Nonce
	}
	if rd.history != nil {
		id, _ := strconv.ParseUint(strings.Trim(rd.path, "/"), 10, 64)
		scope := indexer.Scope{Shard: id, Chain: b.Chain}
		at := indexer.Point{ID: b.ID, Height: b.Height}
		if kind == "height" && height <= b.Height {
			if v, err := rd.history.Block(ctx, scope, at, height); err == nil {
				return detailPage(block(v))
			}
			src := historySource{reader: rd, scope: scope, head: at}
			if v, err := src.atHeight(ctx, height); err == nil {
				return detailPage(v.block)
			}
		} else if kind == "" || kind == "address" {
			filter := "recent"
			value := ""
			if kind == "address" {
				filter = "address"
				value = q
			}
			result, err := rd.history.List(ctx, scope, at, filter, value, cursor, 50)
			if err == nil {
				p.Indexed, p.Next, p.Txs = true, result.Next, result.Rows
				if kind == "" {
					for i := uint64(0); i < 8 && i <= b.Height; i++ {
						v, e := rd.history.Block(ctx, scope, at, b.Height-i)
						if e != nil {
							p.Partial = true
							break
						}
						p.Blocks = append(p.Blocks, block(v).summary())
					}
				}
				return p
			}
			if cursor != "" {
				return page{Title: "分页暂不可用", Error: "索引正在同步或分支已变化，请从第一页重新查询。"}
			}
		}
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
			return page{Title: "区块详情", Block: b.summary(), Txs: b.Txs}
		}
		if i < 8 && kind == "" {
			p.Blocks = append(p.Blocks, b.summary())
		}
		for _, t := range b.Txs {
			if kind == "" || t.From == p.Address || t.To == p.Address {
				p.Txs = append(p.Txs, t)
			}
		}
		if b.Height <= 1 || i == limit-1 {
			break
		}
		b, e = rd.read(ctx, b.Parent)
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

func (app *explorer) serve(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	id, ok := selectedShard(r)
	if !ok {
		http.Error(w, "invalid shard", 400)
		return
	}
	rd := app.reader(id)
	kind, q, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if kind == "search" {
		q = r.URL.Query().Get("q")
	}
	p := rd.load(ctx, kind, strings.ToLower(strings.TrimSpace(q)), r.URL.Query().Get("cursor"))
	p.Shard = id
	if p.Error == "" {
		height, block := p.Head, p.headID
		if p.Block != nil {
			height, block = p.Block.Height, p.Block.ID
		}
		p.Finality = rd.finality(ctx, id, height, block)
		var dynamic bool
		p.IDs, dynamic = app.navigation(ctx, id)
		if dynamic && block != "" && (kind == "" || p.Block != nil) {
			p.Pricing, _ = rd.pricing(ctx, block, height)
		}

	}
	status := http.StatusOK
	if p.Error != "" {
		status = http.StatusNotFound
	}
	respond(w, r, status, "page", p)
}

// The same lookup serves the standalone page and structured clients.
// ABI downloads bypass this renderer.
func respond(w http.ResponseWriter, r *http.Request, status int, kind string, data any) {
	w.Header().Add("Vary", "Accept")
	if r.Header.Get("Accept") == "application/json" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(struct {
			Version int
			Kind    string
			Data    any
		}{2, kind, data}); err != nil {
			log.Print(err)
		}
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := view.ExecuteTemplate(w, kind, data); err != nil {
		log.Print(err)
	}
}

func main() {
	gateway := "http://host.docker.internal:31900/v1/shards"
	if base := os.Getenv("GCK_GATEWAY"); base != "" {
		gateway = strings.TrimRight(base, "/") + "/v1/shards"
	}
	addr := os.Getenv("GCK_LISTEN")
	if addr == "" {
		addr = ":8080"
	}
	app := newExplorer(gateway)
	if err := app.startHistory(context.Background(), os.Getenv("GCK_INDEX_DB")); err != nil {
		log.Fatal(err)
	}
	http.HandleFunc("GET /index/{shard}/{kind}", app.indexQuery)
	http.HandleFunc("GET /contracts", app.contracts)
	http.HandleFunc("POST /contracts", app.contracts)
	http.HandleFunc("GET /", app.serve)
	log.Fatal((&http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second}).ListenAndServe())
}
