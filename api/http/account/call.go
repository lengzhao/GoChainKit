package account

import (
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
	var call query.Call
	if err != nil || jsoncodec.Strict(raw, &call) != nil {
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
	if err == nil {
		result, err = r.engine.(query.CallReader).QueryCall(ctx, s, env, call)
	}
	if errors.Is(err, core.ErrInvalidTransaction) {
		err = api.ErrInvalidInput
	}
	if err = errors.Join(err, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, struct {
		At     string        `json:"at"`
		Result query.Receipt `json:"result"`
	}{wire.Hex(anchor), result})
}
