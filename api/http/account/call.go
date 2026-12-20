package account

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/lengzhao/GoChainKit/api"
	wire "github.com/lengzhao/GoChainKit/api/http"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/common/jsoncodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
)

type callReader interface {
	QueryCall(context.Context, core.StateReader, model.ExecutionContext, execution.Call) (execution.Receipt, error)
}
type queryProtocol interface {
	model.QueryContextProvider
	core.BlockCodec
}

func (r *Routes) call(w http.ResponseWriter, req *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 256<<10))
	var call execution.Call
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
	anchor, s, err := r.query.Snapshot(ctx, at)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	env, err := r.calls.QueryContext(ctx, apiHistory{r.query, r.calls, anchor}, anchor)
	var result execution.Receipt
	if err == nil {
		result, err = r.engine.(callReader).QueryCall(ctx, s, env, call)
	}
	if errors.Is(err, core.ErrInvalidTransaction) {
		err = api.ErrInvalidInput
	}
	if err = errors.Join(err, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, struct {
		At     string            `json:"at"`
		Result execution.Receipt `json:"result"`
	}{wire.Hex(anchor), result})
}

type apiHistory struct {
	query  *api.Service
	codec  core.BlockCodec
	anchor core.ID
}

func (h apiHistory) Protocol() core.ProtocolDescriptor         { return h.query.Protocol() }
func (h apiHistory) Head(ctx context.Context) (core.ID, error) { return h.anchor, ctx.Err() }
func (h apiHistory) Block(ctx context.Context, id core.ID) (core.Block, error) {
	view, err := h.query.Block(ctx, id)
	if err != nil {
		return nil, err
	}
	return h.codec.DecodeBlock(view.Data)
}
