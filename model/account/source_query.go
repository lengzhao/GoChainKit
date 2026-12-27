package account

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	q "github.com/lengzhao/GoChainKit/cap/query/account"
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/core"
)

func (e *Engine) SourceEnabled() bool { return e.contracts != nil && e.contracts.source != nil }
func (e *Engine) ReadSource(ctx context.Context, s core.StateReader, a asset.Address) (q.Source, error) {
	var v q.Source
	raw, ok, err := (stateReader{s}).Get(ctx, SourceKey(a))
	if err != nil {
		return v, err
	}
	if !ok {
		return v, core.ErrNotFound
	}
	r, err := DecodeSource(raw)
	if err != nil {
		return v, err
	}
	if r.Address() != a {
		return v, core.ErrInvalidTransaction
	}
	h := func(x [32]byte) string { return hex.EncodeToString(x[:]) }
	v = q.Source{Address: h(a), Publisher: h(r.Publisher), Transaction: hex.EncodeToString([]byte(r.TxID)), Published: r.Height, Window: r.Window, Due: r.Due, Compiler: h(r.Compiler), Runtime: h(r.Runtime), Code: r.Result.Code, Status: []string{"Pending", "Active", "Rejected"}[r.Result.Status], Raw: r.Source, SourceHash: h(sha256.Sum256(r.Source))}
	if r.Result.Status == Active {
		v.ABI = r.Result.ABI
		v.ABIHash = h(sha256.Sum256(v.ABI))
		v.LinkedHash = h(r.Result.LinkedHash)
		v.ManifestHash = h(r.Result.ManifestHash)
		v.GasHash = h(r.Result.GasProfileHash)
	}
	return v, nil
}
func (e *Engine) QueryView(ctx context.Context, s core.StateReader, env model.ExecutionContext, c Call, params []json.RawMessage) (Receipt, any, error) {
	v, err := e.ReadSource(ctx, s, c.Contract)
	if err != nil {
		return Receipt{}, nil, err
	}
	if v.ABI == nil {
		return Receipt{Status: "inactive"}, nil, nil
	}
	f, err := codec.View(v.ABI, c.Method)
	if err != nil {
		return Receipt{Status: "not_view"}, nil, nil
	}
	c.Args, err = f.Encode(params)
	if err != nil {
		return Receipt{}, nil, core.ErrInvalidTransaction
	}
	r, err := e.QueryCall(ctx, s, env, c)
	if err != nil || r.Status != StatusSuccess {
		return r, nil, err
	}
	out, err := f.Decode(r.Output)
	return r, out, err
}
