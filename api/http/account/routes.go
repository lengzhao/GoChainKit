package account

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/lengzhao/GoChainKit/api"
	wire "github.com/lengzhao/GoChainKit/api/http"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/capability"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

type Config struct{}

// Reader views this model in the outer protocol's state namespace.
type Reader interface {
	core.ProtocolBound
	query.AccountReader
}
type Deps struct {
	Reader   Reader             `json:"reader,omitempty"`
	Protocol core.ProtocolBound `json:"protocol"`
	Query    api.Snapshots      `json:"query"`
}
type Routes struct {
	calls   api.QueryProtocol
	blocks  api.BlockSnapshots
	query   api.Snapshots
	engine  query.AccountReader
	history api.ReceiptHistory
	index   messageIndex
}

func New(_ Config, d Deps) (*Routes, error) {
	engine, err := api.ResolveReader[query.AccountReader](d.Query, d.Protocol, d.Reader)
	if err != nil {
		return nil, fmt.Errorf("account API: %w", err)
	}
	var history api.BoundReceiptHistory
	if _, indexes := engine.(query.MessageIndexer); indexes {
		history, _ = d.Query.(api.BoundReceiptHistory)
		if provider, ok := d.Query.(api.HistoryProvider); ok {
			history = provider.ReceiptHistory()
		}
		if !capability.IsNil(history) {
			if history.LedgerID() != d.Query.LedgerID() {
				return nil, core.ErrLedgerMismatch
			}
			if err := core.RequireCompatible(d.Query.Protocol(), history); err != nil {
				return nil, err
			}
		}
	}
	calls, _ := d.Protocol.(api.QueryProtocol)
	blocks, _ := d.Query.(api.BlockSnapshots)
	return &Routes{query: d.Query, history: history, engine: engine, calls: calls, blocks: blocks}, nil
}
func (r *Routes) Protocol() core.ProtocolDescriptor { return r.query.Protocol() }
func (r *Routes) LedgerID() *core.LedgerIdentity    { return r.query.LedgerID() }
func (r *Routes) Routes() []httpcap.Route {
	routes := []httpcap.Route{{Pattern: "GET /v1/accounts/{address}", Handler: http.HandlerFunc(r.read)}}
	if fees, ok := r.engine.(query.FeeReader); ok {
		routes = append(routes, httpcap.Route{Pattern: "GET /v1/fees", Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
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
			v, readErr := fees.ReadFees(req.Context(), s)
			if err = errors.Join(readErr, s.Close()); err != nil {
				wire.WriteError(w, err)
				return
			}
			v.At = wire.Hex(anchor)
			wire.WriteJSON(w, 200, v)
		})})
	}
	if !capability.IsNil(r.history) {
		routes = append(routes, httpcap.Route{Pattern: "GET /v1/messages/{id}/source", Handler: http.HandlerFunc(r.source)})
	}
	if _, ok := r.engine.(query.MessageReader); ok {
		routes = append(routes, httpcap.Route{Pattern: "GET /v1/messages/{id}", Handler: http.HandlerFunc(r.message)})
	}
	if el, ok := r.engine.(electionReader); ok && el.ElectionEnabled() {
		routes = append(routes,
			httpcap.Route{Pattern: "GET /v1/election", Handler: http.HandlerFunc(r.election)},
			httpcap.Route{Pattern: "GET /v1/election/terms/{term}", Handler: http.HandlerFunc(r.term)},
			httpcap.Route{Pattern: "GET /v1/election/vaults/{candidate}/holders/{owner}", Handler: http.HandlerFunc(r.holding)})
	}
	if _, ok := r.engine.(registryReader); ok {
		routes = append(routes, httpcap.Route{Pattern: "GET /v1/shards/registry", Handler: http.HandlerFunc(r.registry)})
	}
	if _, ok := r.engine.(systemReader); ok {
		routes = append(routes, httpcap.Route{Pattern: "GET /v1/system/{contract}/{method}", Handler: http.HandlerFunc(r.system)})
	}
	if _, ok := r.engine.(query.CallReader); ok && r.calls != nil && r.blocks != nil {

		if _, ok := r.sourceReader(); ok {
			for _, suffix := range []string{"", "/source", "/abi"} {
				routes = append(routes, httpcap.Route{Pattern: "GET /v1/contracts/{address}" + suffix, Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { r.contractSource(w, req, suffix) })})
			}
		}
		routes = append(routes, httpcap.Route{Pattern: "POST /v1/contracts/query", Handler: http.HandlerFunc(r.call)})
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
	anchor, s, err := api.OpenSnapshot(req.Context(), r.query, at)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	var key [32]byte
	copy(key[:], []byte(id))
	result, found, readErr := r.engine.(query.MessageReader).ReadMessageResult(req.Context(), s, key)
	if err = errors.Join(readErr, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, 200, struct {
		At    string `json:"at"`
		ID    string `json:"id"`
		Found bool   `json:"found"`
		query.MessageResult
	}{wire.Hex(anchor), wire.Hex(id), found, result})
}

// registryReader is implemented by account engines hosting the root shard
// management contract (model/account management.go).
type registryReader interface {
	ShardRegistry(context.Context, core.StateReader) ([]shardcap.Registration, error)
}

// registry returns the shards the root management contract registered at
// the requested state (default head).
func (r *Routes) registry(w http.ResponseWriter, req *http.Request) {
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
	value, readErr := r.engine.(registryReader).ShardRegistry(req.Context(), s)
	if err = errors.Join(readErr, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, 200, struct {
		At     string                  `json:"at"`
		Shards []shardcap.Registration `json:"shards"`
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
	anchor, s, err := api.OpenSnapshot(req.Context(), r.query, at)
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

// electionReader is implemented by account engines with candidate vaults
// and term elections (model/account election.go).
type electionReader interface {
	ElectionEnabled() bool
	Election(context.Context, core.StateReader) (any, error)
	ElectionTerm(context.Context, core.StateReader, uint64) (any, bool, error)
	ElectionHolding(ctx context.Context, s core.StateReader, candidate, owner assetcap.Address) (any, error)
}

// atState runs read on the requested state (default head) and writes
// {"at": anchor, field: value}, or 404 when found is false.
func (r *Routes) atState(w http.ResponseWriter, req *http.Request, field string, read func(core.StateReader) (any, bool, error)) {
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
	value, found, readErr := read(s)
	if err = errors.Join(readErr, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, 200, map[string]any{"at": wire.Hex(anchor), "found": found, field: value})
}

func pathAddress(req *http.Request, name string) (assetcap.Address, bool) {
	id, err := wire.ParseID(req.PathValue(name), 32)
	var a assetcap.Address
	if err != nil || len(id) != 32 {
		return a, false
	}
	copy(a[:], []byte(id))
	return a, true
}

func (r *Routes) election(w http.ResponseWriter, req *http.Request) {
	el := r.engine.(electionReader)
	r.atState(w, req, "election", func(s core.StateReader) (any, bool, error) {
		v, err := el.Election(req.Context(), s)
		return v, err == nil, err
	})
}

func (r *Routes) term(w http.ResponseWriter, req *http.Request) {
	n, err := strconv.ParseUint(req.PathValue("term"), 10, 64)
	if err != nil {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	el := r.engine.(electionReader)
	r.atState(w, req, "term", func(s core.StateReader) (any, bool, error) { return el.ElectionTerm(req.Context(), s, n) })
}

func (r *Routes) holding(w http.ResponseWriter, req *http.Request) {
	c, ok1 := pathAddress(req, "candidate")
	o, ok2 := pathAddress(req, "owner")
	if !ok1 || !ok2 {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	el := r.engine.(electionReader)
	r.atState(w, req, "holding", func(s core.StateReader) (any, bool, error) {
		v, err := el.ElectionHolding(req.Context(), s, c, o)
		return v, err == nil, err
	})
}

var _ httpcap.RouteProvider = (*Routes)(nil)

// Native reads use the same snapshot and branch selector as account reads.
type systemReader interface {
	ReadSystem(context.Context, core.StateReader, assetcap.Address, string, uint64) (any, error)
}

func (r *Routes) system(w http.ResponseWriter, req *http.Request) {
	raw, err := wire.ParseID(req.PathValue("contract"), 32)
	if err != nil || len(raw) != 32 {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	var address assetcap.Address
	copy(address[:], raw)
	method := req.PathValue("method")
	var id uint64
	if method == "GetShard" {
		id, err = strconv.ParseUint(req.URL.Query().Get("id"), 10, 64)
		if err != nil || id == 0 {
			wire.WriteError(w, api.ErrInvalidInput)
			return
		}
	} else if req.URL.Query().Has("id") {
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
	v, readErr := r.engine.(systemReader).ReadSystem(req.Context(), s, address, method, id)
	if err = errors.Join(readErr, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, 200, struct {
		At     string `json:"at"`
		Result any    `json:"result"`
	}{wire.Hex(anchor), v})
}

func (r *Routes) sourceReader() (query.SourceReader, bool) {
	if enabled, ok := r.engine.(interface{ SourceEnabled() bool }); ok && !enabled.SourceEnabled() {
		return nil, false
	}
	reader, ok := r.engine.(query.SourceReader)
	return reader, ok
}
