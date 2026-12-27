// Package sourcequeue connects a shard's background builds to account settlement.
package sourcequeue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	q "github.com/lengzhao/GoChainKit/contract/buildqueue"
	"github.com/lengzhao/GoChainKit/contract/settlement"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	cc "github.com/lengzhao/vm/cap/compiler"
)

type Queue interface {
	Await(context.Context, q.Record) (q.Result, error)
	Prefetch(q.Record)
}
type Resolver struct {
	Queue Queue `json:"queue"`
}

var _ account.SourceResolver = Resolver{}

func Record(chain core.ID, shard uint64, r account.SourceRecord) q.Record {
	p := q.Profile{Compiler: fmt.Sprintf("%x", r.Compiler), Runtime: fmt.Sprintf("%x", r.Runtime)}
	job := q.Record{Attempt: fmt.Sprintf("%x/%d/%x/%x/%d", []byte(chain), shard, r.Address(), []byte(r.TxID), r.Height), Key: q.Key{Profile: p, SourceSHA256: fmt.Sprintf("%x", sha256.Sum256(r.Source))}, Source: string(r.Source)}
	if v := r.Result; v.Status == account.Active {
		job.Confirmed = q.Proof{Linked: fmt.Sprintf("%x", v.LinkedHash), Manifest: fmt.Sprintf("%x", v.ManifestHash), ABI: fmt.Sprintf("%x", sha256.Sum256(v.ABI)), Gas: fmt.Sprintf("%x", v.GasProfileHash)}
	}
	return job
}
func (s Resolver) Resolve(ctx context.Context, chain core.ID, shard uint64, r account.SourceRecord) (account.SourceResult, error) {
	var out account.SourceResult
	if err := ctx.Err(); err != nil {
		return out, err
	}
	job := Record(chain, shard, r)
	v, err := s.Queue.Await(ctx, job)
	if err != nil {
		switch cc.Classify(err) {
		case cc.SourceSyntax:
			out.Code = uint64(settlement.Syntax)
		case cc.SourceType:
			out.Code = uint64(settlement.Type)
		case cc.SourcePolicy:
			out.Code = uint64(settlement.Policy)
		default:
			return out, err
		}
		out.Status = account.Rejected
		return out, nil
	}
	out.Status = account.Active
	out.ABI = v.ABIBytes
	for dst, src := range map[*[32]byte]string{&out.LinkedHash: v.Linked, &out.ManifestHash: v.Manifest, &out.GasProfileHash: v.Gas} {
		if n, e := hex.Decode(dst[:], []byte(src)); e != nil || n != 32 {
			return account.SourceResult{}, q.ErrMismatch
		}
	}
	return out, nil
}

func (s Resolver) Prefetch(chain core.ID, shard uint64, r account.SourceRecord) {
	s.Queue.Prefetch(Record(chain, shard, r))
}

// Package checks the full proof even during the activation block, when the
// queue still contains the speculative pending attempt.
func (s Resolver) Package(ctx context.Context, chain core.ID, shard uint64, r account.SourceRecord) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.Result.Status != account.Active {
		return nil, q.ErrMismatch
	}
	job := Record(chain, shard, r)
	v, err := s.Queue.Await(ctx, job)
	if err != nil {
		return nil, err
	}
	if v.Proof != job.Confirmed {
		return nil, q.ErrMismatch
	}
	return v.Package, nil
}
