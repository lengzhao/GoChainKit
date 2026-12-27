package account

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/lengzhao/GoChainKit/api"
	wire "github.com/lengzhao/GoChainKit/api/http"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/common/jsoncodec"
	"github.com/lengzhao/GoChainKit/core"
)

func (r *Routes) call(w http.ResponseWriter, req *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 256<<10))
	var call struct {
		query.Call
		Address string
		Params  []json.RawMessage
	}
	if err != nil || jsoncodec.Strict(raw, &call) != nil {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	reader, ok := r.sourceReader()
	if call.Address != "" {
		id, e := wire.ParseID(call.Address, 32)
		if !ok || e != nil || len(id) != 32 || call.Args != nil || call.Contract != [32]byte{} {
			wire.WriteError(w, api.ErrInvalidInput)
			return
		}
		copy(call.Contract[:], id)
	} else if call.Params != nil {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	at, err := wire.At(req, 4096)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	ctx := req.Context()
	anchor, s, err := api.OpenSnapshot(ctx, r.query, at)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	env, err := r.calls.QueryContext(ctx, api.AnchoredHistory{Query: r.blocks, Decoder: r.calls, Anchor: anchor}, anchor)
	var result query.Receipt
	var value any
	if err == nil {
		if call.Address != "" {
			result, value, err = reader.QueryView(ctx, s, env, call.Call, call.Params)
		} else {
			result, err = r.engine.(query.CallReader).QueryCall(ctx, s, env, call.Call)
		}
	}
	// Await can join local unavailability with the caller's deadline.
	// Classify the request cancellation before joining snapshot close errors.
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if errors.Is(err, core.ErrInvalidTransaction) {
		err = api.ErrInvalidInput
	}
	if err = errors.Join(err, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, struct {
		At     string        `json:"at"`
		Result query.Receipt `json:"result"`
		Value  any           `json:"value,omitempty"`
	}{wire.Hex(anchor), result, value})
}
