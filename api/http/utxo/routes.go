package utxo

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/lengzhao/GoChainKit/api"
	wire "github.com/lengzhao/GoChainKit/api/http"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	modelcap "github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/utxo"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/core"
)

type Config struct{}

// Reader views this model in the outer protocol's state namespace.
type Reader interface {
	core.ProtocolBound
	query.OutputReader
}
type Deps struct {
	Reader   Reader             `json:"reader,omitempty"`
	Protocol core.ProtocolBound `json:"protocol"`
	Query    api.Snapshots      `json:"query"`
}
type Routes struct {
	query   api.Snapshots
	coins   query.CoinReader
	blocks  api.BlockSnapshots
	engine  query.OutputReader
	heights modelcap.BlockHeights
}

func New(_ Config, d Deps) (*Routes, error) {
	engine, err := api.ResolveReader[query.OutputReader](d.Query, d.Protocol, d.Reader)
	if err != nil {
		return nil, fmt.Errorf("utxo API: %w", err)
	}
	heights, _ := d.Protocol.(modelcap.BlockHeights)
	coins, _ := engine.(query.CoinReader)
	blocks, _ := d.Query.(api.BlockSnapshots)
	return &Routes{query: d.Query, engine: engine, heights: heights, coins: coins, blocks: blocks}, nil
}
func (r *Routes) Protocol() core.ProtocolDescriptor { return r.query.Protocol() }
func (r *Routes) LedgerID() *core.LedgerIdentity    { return r.query.LedgerID() }
func (r *Routes) Routes() []httpcap.Route {
	routes := []httpcap.Route{{Pattern: "GET /v1/utxos/{transaction}/{index}", Handler: http.HandlerFunc(r.read)}}
	if r.heights != nil && r.coins != nil && r.blocks != nil {
		routes = append(routes, httpcap.Route{Pattern: "GET /v1/addresses/{address}/utxos", Handler: http.HandlerFunc(r.address)})
	}
	return routes
}

// Balance is anchored to At. Spendable is evaluated for the next block; totals
// cover all coins, while Coins is paged. All amounts/heights are decimal strings.
type Balance = query.UTXOBalance
type Coin = query.UTXOWireCoin

func (r *Routes) address(w http.ResponseWriter, req *http.Request) {
	raw, err := hex.DecodeString(req.PathValue("address"))
	if err != nil || len(raw) != 32 {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	var owner [32]byte
	copy(owner[:], raw)
	limit, offset := 128, 0
	for _, p := range []struct {
		name string
		dst  *int
	}{{"limit", &limit}, {"offset", &offset}} {
		if value := req.URL.Query().Get(p.name); value != "" {
			n, e := strconv.Atoi(value)
			if e != nil || n < 0 {
				wire.WriteError(w, api.ErrInvalidInput)
				return
			}
			*p.dst = n
		}
	}
	if limit < 1 || limit > 256 {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	at, err := wire.At(req, 4096)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	anchor, s, err := api.OpenSnapshot(req.Context(), r.query, at)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	closed := false
	defer func() {
		if !closed {
			_ = s.Close()
		}
	}()
	history := api.AnchoredHistory{Query: r.blocks, Decoder: r.heights, Anchor: anchor}
	b, err := history.Block(req.Context(), anchor)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	height, err := r.heights.BlockHeight(b)
	if err != nil || height == ^uint64(0) {
		wire.WriteError(w, fmt.Errorf("invalid height"))
		return
	}
	coins, err := r.coins.Coins(req.Context(), s, owner, height+1)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	err = s.Close()
	closed = true
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	out := Balance{At: wire.Hex(anchor), Address: hex.EncodeToString(owner[:]), Height: height, Coins: []Coin{}}
	for i, c := range coins {
		if c.Spendable {
			out.Spendable, err = asset.AddUint64(out.Spendable, c.Amount)
		} else {
			out.Immature, err = asset.AddUint64(out.Immature, c.Amount)
		}
		if err != nil {
			wire.WriteError(w, err)
			return
		}
		if i >= offset && i-offset < limit {
			out.Coins = append(out.Coins, Coin{TransactionID: hex.EncodeToString(c.Outpoint.TransactionID[:]), Index: c.Outpoint.Index, Amount: c.Amount, Coinbase: c.Coinbase, CreatedHeight: c.CreatedHeight, MatureHeight: c.MatureHeight, Spendable: c.Spendable})
		}
	}
	if offset < len(coins) && len(coins)-offset > limit {
		out.NextOffset = offset + limit
	}
	wire.WriteJSON(w, 200, out)
}
func (r *Routes) read(w http.ResponseWriter, req *http.Request) {
	id, err := wire.ParseID(req.PathValue("transaction"), 32)
	if err != nil || len(id) != 32 {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	index, err := strconv.ParseUint(req.PathValue("index"), 10, 32)
	if err != nil {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	at, err := wire.At(req, 4096)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	anchor, s, err := api.OpenSnapshot(req.Context(), r.query, at)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	point := query.UTXOOutpoint{Index: uint32(index)}
	copy(point.TransactionID[:], []byte(id))
	value, readErr := r.engine.Lookup(req.Context(), s, point)
	if err = errors.Join(readErr, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, 200, struct {
		At            string `json:"at"`
		TransactionID string `json:"transactionId"`
		Index         uint64 `json:"index,string"`
		Owner         string `json:"owner"`
		Amount        uint64 `json:"amount,string"`
	}{wire.Hex(anchor), wire.Hex(id), index, wire.Hex(core.ID(value.To[:])), value.Amount})
}

var _ httpcap.RouteProvider = (*Routes)(nil)
