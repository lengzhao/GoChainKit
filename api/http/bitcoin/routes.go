// Package bitcoin exposes optional state queries for its native execution model.
package bitcoin

import (
	"errors"
	"fmt"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lengzhao/GoChainKit/api"
	transport "github.com/lengzhao/GoChainKit/api/http"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	query "github.com/lengzhao/GoChainKit/cap/query/bitcoin"
	"github.com/lengzhao/GoChainKit/core"
	"net/http"
	"strconv"
)

type Config struct{}

// Reader views this model in the outer protocol's state namespace.
type Reader interface {
	core.ProtocolBound
	query.BitcoinReader
}
type Deps struct {
	Reader   Reader             `json:"reader,omitempty"`
	Protocol core.ProtocolBound `json:"protocol"`
	Query    api.Snapshots      `json:"query"`
}

type Routes struct {
	query  api.Snapshots
	engine query.BitcoinReader
}

func New(_ Config, d Deps) (*Routes, error) {
	e, err := api.ResolveReader[query.BitcoinReader](d.Query, d.Protocol, d.Reader)
	if err != nil {
		return nil, fmt.Errorf("bitcoin API: %w", err)
	}
	return &Routes{d.Query, e}, nil
}
func (r *Routes) Protocol() core.ProtocolDescriptor { return r.query.Protocol() }
func (r *Routes) LedgerID() *core.LedgerIdentity    { return r.query.LedgerID() }
func (r *Routes) Routes() []httpcap.Route {
	return []httpcap.Route{
		{Pattern: "GET /v1/bitcoin/genesis", Handler: http.HandlerFunc(r.genesis)},
		{Pattern: "GET /v1/bitcoin/utxos/{transaction}/{index}", Handler: http.HandlerFunc(r.output)},
	}
}
func (r *Routes) genesis(w http.ResponseWriter, req *http.Request) {
	type point struct {
		TransactionID string `json:"transactionID"`
		Index         uint32 `json:"index,string"`
	}
	out := []point{}
	for _, p := range r.engine.GenesisOutpoints() {
		out = append(out, point{p.Hash.String(), p.Index})
	}
	transport.WriteJSON(w, 200, struct {
		Outpoints []point `json:"outpoints"`
	}{out})
}
func (r *Routes) output(w http.ResponseWriter, req *http.Request) {
	id, err := chainhash.NewHashFromStr(req.PathValue("transaction"))
	if err != nil || len(req.PathValue("transaction")) != 64 {
		transport.WriteError(w, api.ErrInvalidInput)
		return
	}
	index, err := strconv.ParseUint(req.PathValue("index"), 10, 32)
	if err != nil {
		transport.WriteError(w, api.ErrInvalidInput)
		return
	}
	at, err := transport.At(req, 4096)
	if err != nil {
		transport.WriteError(w, err)
		return
	}
	anchor, s, err := api.OpenSnapshot(req.Context(), r.query, at)
	if err != nil {
		transport.WriteError(w, err)
		return
	}
	out, readErr := r.engine.Output(req.Context(), s, wire.OutPoint{Hash: *id, Index: uint32(index)})
	if err = errors.Join(readErr, s.Close()); err != nil {
		transport.WriteError(w, err)
		return
	}
	transport.WriteJSON(w, 200, struct {
		At string `json:"at"`
		query.BitcoinOutput
	}{transport.Hex(anchor), out})
}

var _ httpcap.RouteProvider = (*Routes)(nil)
