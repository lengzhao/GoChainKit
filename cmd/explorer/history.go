package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	db "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/client/httpapi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/indexer"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

type historyReader interface {
	Head(context.Context, indexer.Scope) (indexer.Point, error)
	Block(context.Context, indexer.Scope, indexer.Point, uint64) (indexer.Block, error)
	ByHash(context.Context, indexer.Scope, indexer.Point, string) (indexer.Block, error)
	Transaction(context.Context, indexer.Scope, indexer.Point, string) (indexer.Transaction, error)
	List(context.Context, indexer.Scope, indexer.Point, string, string, string, int) (indexer.Page, error)
}
type historyWriter interface {
	Advance(context.Context, indexer.Scope, indexer.Point, indexer.Source) (indexer.Point, error)
}
type historySource struct {
	dynamic bool
	reader
	scope    indexer.Scope
	head     indexer.Point
	platform [32]byte
}

func (rd reader) checked(ctx context.Context, path string, out any) error {
	return rd.api.RequestChecked(ctx, http.MethodGet, rd.path+path, nil, out, func(h http.Header) error {
		ids := h.Values("X-Shard")
		if len(ids) != 1 || "/"+ids[0]+"/" != rd.path {
			return errors.New("index: wrong shard")
		}
		return nil
	})
}

func checkedBlock(w wire) (block, error) {
	var env composed.Envelope
	if err := wirecodec.Unmarshal(w.Data, &env); err != nil {
		return block{}, err
	}
	if !env.MatchesInlineBody() || env.Header.Type != composed.ShardBlockType || len(env.Header.Binding) != 32 || hex.EncodeToString([]byte(env.ID())) != w.ID {
		return block{}, errors.New("index: invalid block identity")
	}
	return decode(w)
}

func (rd reader) snapshot(ctx context.Context) (historySource, error) {
	var w wire
	if err := rd.checked(ctx, "chain/head", &w); err != nil {
		return historySource{}, err
	}
	b, err := checkedBlock(w)
	if err != nil {
		return historySource{}, err
	}
	id, _ := strconv.ParseUint(strings.Trim(rd.path, "/"), 10, 64)
	return historySource{reader: rd, scope: indexer.Scope{Shard: id, Chain: b.Chain}, head: indexer.Point{ID: b.ID, Height: b.Height}}, nil
}

type historyBlock struct {
	block
	receipts []wire
	env      composed.Envelope
}

func (s historySource) atHeight(ctx context.Context, h uint64) (historyBlock, error) {
	var w struct {
		wire
		Receipts []wire
		At       string
		Height   uint64 `json:"height,string"`
	}
	err := s.checked(ctx, fmt.Sprintf("chain/heights/%d?at=%s&receipts=1", h, s.head.ID), &w)
	var apiErr *httpapi.APIError
	if errors.As(err, &apiErr) && (apiErr.Status == http.StatusInternalServerError || apiErr.Status == http.StatusRequestEntityTooLarge) {
		// A block plus its receipts may exceed the HTTP response budget.
		err = s.checked(ctx, fmt.Sprintf("chain/heights/%d?at=%s", h, s.head.ID), &w)
	}
	if notFound(err) {
		// Existing node graphs may only expose the canonical ID by height.
		f := s.finalityAt(ctx, h)
		if f == "" {
			return historyBlock{}, err
		}
		err = s.checked(ctx, "blocks/"+f, &w.wire)
		if w.ID != f {
			return historyBlock{}, indexer.ErrStale
		}
		w.At, w.Height = s.head.ID, h
	}
	if err != nil {
		return historyBlock{}, err
	}
	b, err := checkedBlock(w.wire)
	if err != nil {
		return historyBlock{}, err
	}
	if w.At != s.head.ID || w.Height != h || b.Height != h || b.Chain != s.scope.Chain || h == s.head.Height && b.ID != s.head.ID {
		return historyBlock{}, indexer.ErrStale
	}
	var env composed.Envelope
	if e := wirecodec.Unmarshal(w.Data, &env); e != nil {
		return historyBlock{}, e
	}
	return historyBlock{b, w.Receipts, env}, nil
}

func (s historySource) finalityAt(ctx context.Context, h uint64) string {
	var f struct {
		Shard  uint64
		Height uint64 `json:"height,string"`
		Block  string
	}
	if s.checked(ctx, fmt.Sprintf("chain/finality/%d", h), &f) != nil || f.Height != h || f.Shard != s.scope.Shard || !validHash(f.Block) {
		return ""
	}
	return f.Block
}

func (s historySource) At(ctx context.Context, h uint64) (indexer.Block, error) {
	b, err := s.atHeight(ctx, h)
	if err != nil {
		return indexer.Block{}, err
	}
	if b.receipts != nil && len(b.receipts) != len(b.Txs) {
		return indexer.Block{}, indexer.ErrStale
	}
	var used uint64
	rs := make([]core.Receipt, len(b.Txs))
	for i := range b.Txs {
		t := &b.Txs[i]
		var w wire
		if b.receipts != nil {
			w = b.receipts[i]
		} else {
			var single struct {
				wire
				Index *uint64 `json:"index,string"`
			}
			if err = s.checked(ctx, "receipts/"+t.ID, &single); err != nil {
				return indexer.Block{}, err
			}
			if single.BlockID != b.ID || single.Index == nil || *single.Index != uint64(i) {
				return indexer.Block{}, indexer.ErrStale
			}
			w = single.wire
		}
		if w.ID != t.ID {
			return indexer.Block{}, indexer.ErrStale
		}
		id, _ := hex.DecodeString(t.ID)
		rs[i] = core.Receipt{TransactionID: core.ID(id), Data: w.Data}
		r, e := account.DecodeReceipt(w.Data)
		if e != nil {
			return indexer.Block{}, e
		}
		if r.GasUsed > ^uint64(0)-used {
			return indexer.Block{}, indexer.ErrStale
		}
		used += r.GasUsed
		t.Status, t.Fee = r.Status, money(r.Fee)
		if r.Status != account.StatusSuccess {
			continue
		}
		if t.Kind != "" && strings.HasPrefix(r.Contract, "contract_") {
			t.Contract = strings.TrimPrefix(r.Contract, "contract_")
		}
		for _, ev := range r.Events {
			t.Events = append(t.Events, ev.Kind)
		}
		if len(r.Messages) > 0 {
			msgs, e := account.ReceiptMessages(w.Data, s.platform)
			if e != nil {
				return indexer.Block{}, e
			}
			for j, m := range msgs {
				if m.Origin != s.scope.Shard || hex.EncodeToString(m.OriginTx[:]) != t.ID || m.Seq != uint32(j) {
					return indexer.Block{}, indexer.ErrStale
				}
				id := m.ID()
				t.Messages = append(t.Messages, hex.EncodeToString(id[:]))
			}
		}
	}
	if !b.env.MatchesReceipts(rs) {
		return indexer.Block{}, errors.New("receipt root mismatch")
	}
	if s.dynamic {
		v, e := s.pricing(ctx, b.ID, h)
		if e != nil {
			return indexer.Block{}, e
		}
		if v.GasUsed != used || v.Transactions != uint64(len(rs)) {
			return indexer.Block{}, indexer.ErrStale
		}
		b.Pricing = &indexer.FeePoint{Applied: v.AppliedPrice.String(), Next: v.BaseGasPrice.String(), GasUsed: used, LoadBPS: v.Load}
	}
	return indexer.Block(b.block), nil
}

func (app *explorer) startHistory(ctx context.Context, path string) error {
	var store db.Backend
	if path == ":memory:" {
		store = backend.NewMemory()
	} else {
		if path == "" {
			path = "data/explorer-index.db"
		}
		disk, e := backend.NewBolt(backend.BoltConfig{Path: path})
		if e != nil {
			return e
		}
		store = disk
	}
	idx, e := indexer.New(indexer.Config{}, indexer.Deps{Backend: store})
	if e != nil {
		return e
	}
	if e = idx.Start(ctx); e != nil {
		return e
	}
	app.history = idx
	go func() { defer idx.Stop(context.Background()); app.follow(ctx, idx) }()
	return nil
}

// One batch per shard per round keeps a busy chain from monopolizing backfill.
func (app *explorer) follow(ctx context.Context, idx historyWriter) {
	for ctx.Err() == nil {
		delay := 500 * time.Millisecond
		var list struct {
			Platform string
			Shards   []struct {
				ID         uint64
				DynamicFee bool
				Chain      string
				Head       struct{ ID string }
			}
		}
		err := app.api.Request(ctx, http.MethodGet, "", nil, &list)
		raw, e := hex.DecodeString(list.Platform)
		if err != nil || e != nil || len(raw) != 32 {
			delay = 3 * time.Second
			log.Printf("history: gateway topology unavailable: %v", err)
		} else {
			for _, sh := range list.Shards {
				if sh.ID == 0 {
					continue
				}
				scope := indexer.Scope{Shard: sh.ID, Chain: sh.Chain}
				if p, err := app.history.Head(ctx, scope); err == nil && p.ID == sh.Head.ID {
					continue
				}
				s, e := app.reader(strconv.FormatUint(sh.ID, 10)).snapshot(ctx)
				if e == nil && s.scope != scope {
					e = errors.New("gateway chain mismatch")
				}
				if e == nil {
					s.dynamic = sh.DynamicFee
					copy(s.platform[:], raw)
					var p indexer.Point
					p, e = idx.Advance(ctx, s.scope, s.head, s)
					if e == nil && p != s.head {
						delay = 10 * time.Millisecond
					}
				}
				if e != nil {
					log.Printf("history shard %d: %v", sh.ID, e)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (app *explorer) indexQuery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("shard")
	shard, e := strconv.ParseUint(id, 10, 64)
	if e != nil || shard == 0 || strconv.FormatUint(shard, 10) != id {
		http.Error(w, "invalid shard", 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	s, e := app.reader(id).snapshot(ctx)
	if e != nil {
		http.Error(w, "head unavailable", 503)
		return
	}
	at, e := app.history.Head(ctx, s.scope)
	if e != nil && !errors.Is(e, db.ErrNotFound) {
		http.Error(w, "index unavailable", 503)
		return
	}
	kind := r.PathValue("kind")
	q := r.URL.Query()
	var out any
	if kind == "status" {
		out = map[string]any{"head": s.head, "indexed": at, "ready": at == s.head, "scope": s.scope}
		e = nil
	} else if at != s.head {
		http.Error(w, "index catching up", 503)
		return
	} else {
		value := q.Get("value")
		switch kind {
		case "balance":
			h, err := strconv.ParseUint(q.Get("height"), 10, 64)
			if err != nil || !validHash(value) {
				http.Error(w, "invalid address or height", 400)
				return
			}
			var b indexer.Block
			b, e = app.history.Block(ctx, s.scope, at, h)
			if e == nil {
				var state struct {
					At, Address, Nonce string
					Balance            *asset.Amount
				}
				e = s.checked(ctx, "accounts/"+value+"?at="+b.ID, &state)
				if notFound(e) {
					e = db.ErrNotFound
				}
				if e == nil && (state.At != b.ID || state.Address != value || state.Balance == nil || state.Nonce == "") {
					e = indexer.ErrStale
				}
				out = state
			}
		case "height":
			h, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				http.Error(w, "invalid height", 400)
				return
			}
			out, e = app.history.Block(ctx, s.scope, at, h)
		case "block", "tx":
			if !validHash(value) {
				http.Error(w, "invalid hash", 400)
				return
			}
			if kind == "block" {
				out, e = app.history.ByHash(ctx, s.scope, at, value)
			} else {
				out, e = app.history.Transaction(ctx, s.scope, at, value)
			}
		default:
			limit := 50
			if q.Has("limit") {
				limit, _ = strconv.Atoi(q.Get("limit"))
			}
			out, e = app.history.List(ctx, s.scope, at, kind, value, q.Get("cursor"), limit)
		}
	}
	if e != nil {
		status := 503
		switch {
		case errors.Is(e, indexer.ErrInvalid):
			status = 400
		case errors.Is(e, db.ErrNotFound):
			status = 404
		case errors.Is(e, indexer.ErrStale):
			status = 409
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func detailPage(b block) page { return page{Title: "区块详情", Block: b.summary(), Txs: b.Txs} }

func (rd reader) indexedDetail(ctx context.Context, kind, id string) (page, bool) {
	s, e := rd.snapshot(ctx)
	if e != nil {
		return page{}, false
	}
	if kind != "block" {
		t, e := rd.history.Transaction(ctx, s.scope, s.head, id)
		if e == nil {
			b, e := rd.history.Block(ctx, s.scope, s.head, t.Height)
			if e == nil && b.ID == t.Block {
				return page{Title: "交易详情", Tx: &t, Block: block(b).summary()}, true
			}
		}
	}
	if kind != "tx" {
		b, e := rd.history.ByHash(ctx, s.scope, s.head, id)
		if e == nil {
			return detailPage(block(b)), true
		}
	}
	return page{}, false
}

func (rd reader) pricing(ctx context.Context, id string, height uint64) (*query.FeeView, error) {
	var v query.FeeView
	if err := rd.checked(ctx, "fees?at="+id, &v); err != nil {
		return nil, err
	}
	if !v.Dynamic || v.At != id || v.Height != height || fmt.Sprintf("/%d/", v.Shard) != rd.path || v.BaseGasPrice.IsZero() || v.Load > 10000 {
		return nil, indexer.ErrStale
	}
	return &v, nil
}
