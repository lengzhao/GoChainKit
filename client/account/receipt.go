// Package accountclient interprets account receipts and delegation results.
package accountclient

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/lengzhao/GoChainKit/client/gateway"
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
)

// Receipt adds the canonical transaction location to the common execution receipt.
type Receipt struct {
	ID      string `json:"id"`
	Shard   uint64 `json:"shard"`
	BlockID string `json:"blockId"`
	Index   uint64 `json:"index,string"`
	account.Receipt
	Result any `json:"result,omitempty"` // decoded call output (--result)
}

// Decode sets Result from a successful call's output as type kind.
func (r *Receipt) Decode(kind string) error {
	if kind == "" || r.Status != account.StatusSuccess || r.Output == nil {
		return nil
	}
	var e error
	switch kind {
	case "int64":
		var v int64
		e = codec.DecodeOutput(r.Output, &v)
		r.Result = v
	case "uint64":
		var v uint64
		e = codec.DecodeOutput(r.Output, &v)
		r.Result = v
	case "string":
		var v string
		e = codec.DecodeOutput(r.Output, &v)
		r.Result = v
	case "bool":
		var v bool
		e = codec.DecodeOutput(r.Output, &v)
		r.Result = v
	case "bytes":
		var v []byte
		e = codec.DecodeOutput(r.Output, &v)
		r.Result = hex.EncodeToString(v)
	default:
		return fmt.Errorf("--result %q not in int64|uint64|string|bool|bytes", kind)
	}
	return e
}

// DecodeReceipt interprets the account payload after transport completes.
func DecodeReceipt(in gateway.RawReceipt) (Receipt, error) {
	r, err := account.DecodeReceipt(in.Data)
	if err != nil {
		return Receipt{}, err
	}
	return Receipt{ID: in.ID, Shard: in.Shard, BlockID: in.BlockID, Index: in.Index, Receipt: r}, nil
}

type Querier interface {
	Query(context.Context, string, any) error
}

// A delegation can mint shares or return principal to the voter. Neither
// outcome is a transfer to the candidate account.
func WaitVote(ctx context.Context, g Querier, id string, call system.Invocation) (system.StakeResult, error) {
	if (call.Method != "Delegate" && call.Method != "Register") || call.Shard == nil || call.Destination() == nil {
		return system.StakeResult{}, errors.New("cross-shard election deposit required")
	}
	path := fmt.Sprintf("/v1/shards/%d/messages/%s", *call.Destination(), id)
	for {
		var v struct {
			Found  bool
			Output []byte
		}
		if err := g.Query(ctx, path, &v); err != nil {
			return system.StakeResult{}, err
		}
		if v.Found {
			var r system.StakeResult
			if err := wirecodec.Unmarshal(v.Output, &r); err != nil {
				return r, err
			}
			if r.Origin != *call.Shard || r.Voter != call.Sender() || r.Candidate != call.Target() || r.Amount != call.Amount() || (r.Status != system.StakeMinted && r.Status != system.StakeCredited) {
				return system.StakeResult{}, fmt.Errorf("inconsistent vote result for %s", id)
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			return system.StakeResult{}, fmt.Errorf("vote %s: %w", id, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}
