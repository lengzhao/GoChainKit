package account

import (
	"errors"
	"fmt"
	"github.com/lengzhao/GoChainKit/api"
	wire "github.com/lengzhao/GoChainKit/api/http"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/capability"
	httpcap "github.com/lengzhao/GoChainKit/cap/http"
	modelcap "github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/core"
	"net/http"
	"strconv"
)

type Config struct{}
type Deps struct {
	Protocol modelcap.Provider `json:"protocol"`
	Query    *api.Service      `json:"query"`
}
type Routes struct {
	query     *api.Service
	engine    query.AccountReader
	transfers query.TransferReader // nil when the model keeps no hop records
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
	transfers, _ := d.Protocol.ExecutionModel().(query.TransferReader)
	return &Routes{query: d.Query, engine: engine, transfers: transfers}, nil
}
func (r *Routes) Protocol() core.ProtocolDescriptor { return r.query.Protocol() }
func (r *Routes) LedgerID() *core.LedgerIdentity    { return r.query.LedgerID() }
func (r *Routes) Routes() []httpcap.Route {
	out := []httpcap.Route{{Pattern: "GET /v1/accounts/{address}", Handler: http.HandlerFunc(r.read)}}
	if r.transfers != nil {
		out = append(out, httpcap.Route{Pattern: "GET /v1/transfers/{origin}/{tx}", Handler: http.HandlerFunc(r.transfer)})
	}
	return out
}

// transfer reads this chain's record of cross-shard message (origin, tx)
// (cross-shard.md D10) at head or ?at=: what the chain did with it, in which
// slot and block, and whether that block is final. Records live in state, so
// a reorg removes replaced ones.
func (r *Routes) transfer(w http.ResponseWriter, req *http.Request) {
	origin, err := strconv.ParseUint(req.PathValue("origin"), 10, 32)
	if err != nil || req.PathValue("origin") != strconv.FormatUint(origin, 10) {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	id, err := wire.ParseID(req.PathValue("tx"), 32)
	if err != nil || len(id) != 32 {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	var tx [32]byte
	copy(tx[:], []byte(id))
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
	rec, found, readErr := r.transfers.ReadTransfer(req.Context(), s, uint32(origin), tx)
	if err = errors.Join(readErr, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	out := TransferView{At: wire.Hex(anchor), Origin: uint32(origin), Tx: wire.Hex(id), Found: found}
	if found {
		out.Role, out.Dst, out.NextHop, out.Slot, out.Height, out.Amount = rec.Role.String(), rec.Dst, rec.NextHop, rec.Slot, rec.Height, rec.Amount
		place, err := r.query.Place(req.Context(), anchor, rec.Height)
		if err != nil {
			wire.WriteError(w, err)
			return
		}
		out.Block, out.Final = wire.Hex(place.Block), place.Final
		if place.Finalized != "" {
			out.Finalized, out.FinalizedHeight = wire.Hex(place.Finalized), place.FinalizedHeight
		}
	}
	wire.WriteJSON(w, 200, out)
}

// TransferView is the JSON answer of GET /v1/transfers/{origin}/{tx}. At is
// the snapshot the answer was read at; Block is the block of At's chain that
// processed the message (at Height), and Final tells whether that block is
// final by At's chain, whose finalized block is Finalized. A wallet waits for
// Final on the destination, or reads again with ?at=<Finalized>.
type TransferView struct {
	At              string `json:"at"`
	Origin          uint32 `json:"origin"`
	Tx              string `json:"tx"`
	Found           bool   `json:"found"`
	Role            string `json:"role,omitempty"`
	Dst             uint32 `json:"dst"`
	NextHop         uint32 `json:"nextHop"`
	Slot            uint64 `json:"slot,string"`
	Height          uint64 `json:"height,string"`
	Amount          uint64 `json:"amount,string"`
	Block           string `json:"block,omitempty"`
	Final           bool   `json:"final"`
	Finalized       string `json:"finalized,omitempty"`
	FinalizedHeight uint64 `json:"finalizedHeight,string"`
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
		At      string `json:"at"`
		Address string `json:"address"`
		Balance uint64 `json:"balance,string"`
		Nonce   uint64 `json:"nonce,string"`
	}{wire.Hex(anchor), wire.Hex(id), value.Balance, value.Nonce})
}

var _ httpcap.RouteProvider = (*Routes)(nil)
