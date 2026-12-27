package account

import (
	"encoding/json"
	"errors"
	"github.com/lengzhao/GoChainKit/api"
	wire "github.com/lengzhao/GoChainKit/api/http"
	q "github.com/lengzhao/GoChainKit/cap/query/account"
	"net/http"
)

func (r *Routes) contractSource(w http.ResponseWriter, req *http.Request, suffix string) {
	a, ok := pathAddress(req, "address")
	at, err := wire.At(req, 4096)
	if !ok || err != nil {
		wire.WriteError(w, api.ErrInvalidInput)
		return
	}
	ctx := req.Context()
	anchor, s, err := api.OpenSnapshot(ctx, r.query, at)
	if err != nil {
		wire.WriteError(w, err)
		return
	}
	v, err := r.engine.(q.SourceReader).ReadSource(ctx, s, a)
	if err = errors.Join(err, s.Close()); err != nil {
		wire.WriteError(w, err)
		return
	}
	out := map[string]any{"at": wire.Hex(anchor), "contract": v, "type": "source", "canQuery": v.ABI != nil}
	switch suffix {
	case "/source":
		out["source"] = v.Raw
	case "/abi":
		if v.ABI == nil {
			out["error"] = "abi_unavailable"
			wire.WriteJSON(w, 409, out)
			return
		}
		out["abi"] = json.RawMessage(v.ABI)
	default:
		env, err := r.calls.QueryContext(ctx, api.AnchoredHistory{Query: r.blocks, Decoder: r.calls, Anchor: anchor}, anchor)
		if err != nil {
			wire.WriteError(w, err)
			return
		}
		if h, ok := env.(interface{ Height() uint64 }); ok {
			out["height"] = h.Height()
		}
	}
	wire.WriteJSON(w, 200, out)
}
