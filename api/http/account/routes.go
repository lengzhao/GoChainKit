package account

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/lengzhao/GoChainKit/api"
	wire "github.com/lengzhao/GoChainKit/api/http"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/capability"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	modelcap "github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/core"
)

type Config struct{}
type Deps struct {
	Protocol modelcap.Provider `json:"protocol"`
	Query    *api.Service      `json:"query"`
}
type Routes struct {
	query  *api.Service
	engine query.AccountReader
}

func New(_ Config, d Deps) (*Routes, error) {
	if capability.IsNil(d.Protocol) || d.Query == nil {
		return nil, fmt.Errorf("account API protocol and query required")
	}
	if err := core.RequireCompatible(d.Query.Protocol(), d.Protocol); err != nil {
		return nil, err
	}
	engine, ok := d.Protocol.ExecutionModel().(query.AccountReader)
	if !ok || capability.IsNil(engine) {
		return nil, fmt.Errorf("account API requires active account engine")
	}
	return &Routes{d.Query, engine}, nil
}
func (r *Routes) Protocol() core.ProtocolDescriptor { return r.query.Protocol() }
func (r *Routes) LedgerID() *core.LedgerIdentity    { return r.query.LedgerID() }
func (r *Routes) Routes() []httpcap.Route {
	routes := []httpcap.Route{{Pattern: "GET /v1/accounts/{address}", Handler: http.HandlerFunc(r.read)}}
	if _, ok := r.engine.(query.CallReader); ok {
		routes = append(routes, httpcap.Route{Pattern: "GET /v1/messages/{id}", Handler: http.HandlerFunc(r.message)})
	}
	if _, ok := r.engine.(registryReader); ok {
		routes = append(routes, httpcap.Route{Pattern: "GET /v1/shards/registry", Handler: http.HandlerFunc(r.registry)})
	}
	return routes
}

// message reads the result of a consumed cross-chain call by message ID at
// the head or ?at. found false means this branch has not consumed it (yet).
func (r *Routes) message(w http.ResponseWriter, req *http.Request) {
	id, err := wire.ParseID(req.PathValue("id"), 32)
	if err != nil || len(id) != 32 {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	at, err := wire.At(req, 4096)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	anchor, s, err := r.query.Snapshot(req.Context(), at)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	var key [32]byte
	copy(key[:], []byte(id))
	result, found, readErr := r.engine.(query.CallReader).ReadCallResult(req.Context(), s, key)
	if err = errors.Join(readErr, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, 200, struct {
		At    string `json:"at"`
		ID    string `json:"id"`
		Found bool   `json:"found"`
		query.CallResult
	}{wire.Hex(anchor), wire.Hex(id), found, result})
}

// registryReader is implemented by account engines hosting the root shard
// management contract (model/account management.go).
type registryReader interface {
	ShardRegistry(context.Context, core.StateReader) (any, error)
}

// registry returns the shards the root management contract registered at
// the requested state (default head).
func (r *Routes) registry(w http.ResponseWriter, req *http.Request) {
	at, err := wire.At(req, 4096)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	anchor, s, err := r.query.Snapshot(req.Context(), at)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	value, readErr := r.engine.(registryReader).ShardRegistry(req.Context(), s)
	if err = errors.Join(readErr, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, 200, struct {
		At     string `json:"at"`
		Shards any    `json:"shards"`
	}{wire.Hex(anchor), value})
}
func (r *Routes) read(w http.ResponseWriter, req *http.Request) {
	id, err := wire.ParseID(req.PathValue("address"), 32)
	if err != nil || len(id) != 32 {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	var address assetcap.Address
	copy(address[:], []byte(id))
	// Accounts are per chain (protocol.md D4): every address may hold an
	// independent account on this shard, so no address is misdirected.
	at, err := wire.At(req, 4096)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	anchor, s, err := r.query.Snapshot(req.Context(), at)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	value, readErr := r.engine.ReadAccount(req.Context(), s, address)
	if err = errors.Join(readErr, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, 200, struct {
		At      string          `json:"at"`
		Address string          `json:"address"`
		Balance assetcap.Amount `json:"balance"`
		Nonce   uint64          `json:"nonce,string"`
	}{wire.Hex(anchor), wire.Hex(id), value.Balance, value.Nonce})
}

var _ httpcap.RouteProvider = (*Routes)(nil)
