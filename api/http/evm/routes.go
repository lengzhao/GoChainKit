// Package evm exposes optional state queries for its native execution model.
package evm

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ethereum/go-ethereum/common"
	"github.com/lengzhao/GoChainKit/api"
	transport "github.com/lengzhao/GoChainKit/api/http"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	query "github.com/lengzhao/GoChainKit/cap/query/evm"
	"github.com/lengzhao/GoChainKit/core"
	"io"
	"net/http"
	"strings"
)

type Config struct{}

// Reader views this model in the outer protocol's state namespace.
type Reader interface {
	core.ProtocolBound
	query.StateReader
}
type Deps struct {
	Reader   Reader             `json:"reader,omitempty"`
	Protocol core.ProtocolBound `json:"protocol"`
	Query    api.Snapshots      `json:"query"`
}

type Routes struct {
	query    api.Snapshots
	engine   query.StateReader
	contexts api.QueryProtocol
	blocks   api.BlockSnapshots
	caller   query.CallReader
}

func New(_ Config, d Deps) (*Routes, error) {
	e, err := api.ResolveReader[query.StateReader](d.Query, d.Protocol, d.Reader)
	if err != nil {
		return nil, fmt.Errorf("evm API: %w", err)
	}
	contexts, _ := d.Protocol.(api.QueryProtocol)
	blocks, _ := d.Query.(api.BlockSnapshots)
	caller, _ := e.(query.CallReader)
	return &Routes{query: d.Query, engine: e, contexts: contexts, blocks: blocks, caller: caller}, nil
}
func (r *Routes) Protocol() core.ProtocolDescriptor { return r.query.Protocol() }
func (r *Routes) LedgerID() *core.LedgerIdentity    { return r.query.LedgerID() }
func (r *Routes) Routes() []httpcap.Route {
	routes := []httpcap.Route{
		{Pattern: "GET /v1/evm/accounts/{address}", Handler: http.HandlerFunc(r.account)},
		{Pattern: "GET /v1/evm/storage/{address}/{key}", Handler: http.HandlerFunc(r.storage)},
	}
	if r.caller != nil && r.contexts != nil && r.blocks != nil {
		routes = append(routes, httpcap.Route{Pattern: "POST /v1/evm/call", Handler: http.HandlerFunc(r.call)})
	}
	return routes
}
func (r *Routes) account(w http.ResponseWriter, req *http.Request) {
	if !common.IsHexAddress(req.PathValue("address")) {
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
	value, readErr := r.engine.Account(req.Context(), s, common.HexToAddress(req.PathValue("address")))
	if err = errors.Join(readErr, s.Close()); err != nil {
		transport.WriteError(w, err)
		return
	}
	transport.WriteJSON(w, 200, struct {
		At      string `json:"at"`
		Balance string `json:"balance"`
		Nonce   uint64 `json:"nonce,string"`
		Code    []byte `json:"code"`
	}{transport.Hex(anchor), value.Balance, value.Nonce, value.Code})
}
func (r *Routes) storage(w http.ResponseWriter, req *http.Request) {
	key, err := hex.DecodeString(strings.TrimPrefix(req.PathValue("key"), "0x"))
	if err != nil || len(key) != 32 || !common.IsHexAddress(req.PathValue("address")) {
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
	value, readErr := r.engine.Storage(req.Context(), s, common.HexToAddress(req.PathValue("address")), common.BytesToHash(key))
	if err = errors.Join(readErr, s.Close()); err != nil {
		transport.WriteError(w, err)
		return
	}
	transport.WriteJSON(w, 200, struct {
		At    string `json:"at"`
		Value string `json:"value"`
	}{transport.Hex(anchor), value.Hex()})
}

type callInput struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Data  []byte `json:"data"`
	Value string `json:"value"`
	Gas   uint64 `json:"gas,string"`
}

func (r *Routes) call(w http.ResponseWriter, req *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 2<<20))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			transport.WriteError(w, api.ErrTooLarge)
		} else {
			transport.WriteError(w, api.ErrInvalidInput)
		}
		return
	}
	var input callInput
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var extra any
	if d.Decode(&input) != nil || d.Decode(&extra) != io.EOF || !common.IsHexAddress(input.To) || input.From != "" && !common.IsHexAddress(input.From) {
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
	execution, err := r.contexts.QueryContext(req.Context(), api.AnchoredHistory{Query: r.blocks, Decoder: r.contexts, Anchor: anchor}, anchor)
	if err != nil {
		transport.WriteError(w, errors.Join(err, s.Close()))
		return
	}
	result, callErr := r.caller.CallInContext(req.Context(), s, query.EVMCallRequest{From: common.HexToAddress(input.From), To: common.HexToAddress(input.To), Data: input.Data, Value: input.Value, Gas: input.Gas}, execution)
	closeErr := s.Close()
	err = errors.Join(callErr, closeErr)
	if closeErr != nil {
		transport.WriteError(w, err)
		return
	}
	status := 200
	if err != nil {
		if errors.Is(err, query.ErrEVMCallInput) {
			transport.WriteError(w, api.ErrInvalidInput)
			return
		}
		if errors.Is(err, query.ErrEVMCallExecution) {
			status = 422
		} else {
			transport.WriteError(w, err)
			return
		}
	}
	transport.WriteJSON(w, status, struct {
		At       string `json:"at"`
		Data     []byte `json:"data"`
		GasUsed  uint64 `json:"gasUsed,string"`
		Reverted bool   `json:"reverted"`
	}{transport.Hex(anchor), result.Data, result.GasUsed, result.Reverted})
}

var _ httpcap.RouteProvider = (*Routes)(nil)
