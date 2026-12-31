package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/client/httpapi"
	"github.com/lengzhao/GoChainKit/model/system"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
)

func (s *server) systemGet(ctx context.Context, path string, out any) error {
	c := httpapi.Client{BaseURL: s.gw.BaseURL, HTTP: s.gw.HTTP}
	return c.Request(ctx, http.MethodGet, "/v1/shards"+path, nil, out)
}
func (s *server) systemState(ctx context.Context, shard uint64, pub []byte) wallet.SystemState {
	state := wallet.ReadSystemState(shard, func(path string, out any) error { return s.systemGet(ctx, path, out) })
	state.Sender, _ = wallet.SPCAddress(pub)
	return state
}

// Only query the current credential's position. Serialize uint64 identifiers losslessly.
func (s *server) electionOptions(ctx context.Context, pub []byte, q *contractInput) (any, error) {
	if q == nil || q.Shard == 0 {
		return nil, fmt.Errorf("请选择分片")
	}
	if q.Target == "" {
		var r struct {
			Result struct{ Candidates []system.CandidateView }
		}
		if err := s.systemGet(ctx, fmt.Sprintf("/%d/system/%x/GetElection", q.Shard, system.Election.Address()), &r); err != nil {
			return nil, err
		}
		rows := []object{}
		for _, c := range r.Result.Candidates {
			rows = append(rows, object{"address": fmt.Sprintf("%x", c.Address), "resigned": c.Resigned != 0, "member": string(c.Member.ID)})
		}
		return rows, nil
	}
	a, err := wallet.ParseAddress(q.Target)
	if err != nil {
		return nil, err
	}
	owner, err := wallet.SPCAddress(pub)
	if err != nil {
		return nil, err
	}
	var r struct{ Holding system.Holding }
	if err = s.systemGet(ctx, fmt.Sprintf("/%d/election/vaults/%x/holders/%x", q.Shard, a, owner), &r); err != nil {
		return nil, err
	}
	tickets := []object{}
	for _, t := range r.Holding.Tickets {
		if !t.Redeemed {
			tickets = append(tickets, object{"number": strconv.FormatUint(t.Number, 10), "unlock": strconv.FormatUint(t.Unlock, 10), "value": t.Value.Coins()})
		}
	}
	return object{"shares": r.Holding.Active.String(), "value": r.Holding.Value.Coins(), "tickets": tickets}, nil
}

func (s *server) bond(ctx context.Context, shard uint64) (asset.Amount, error) {
	var r struct {
		Result struct{ Config system.ElectionConfig }
	}
	err := s.systemGet(ctx, fmt.Sprintf("/%d/system/%x/GetElection", shard, system.Election.Address()), &r)
	if err != nil || r.Result.Config.MinSelfStake.IsZero() {
		return asset.Amount{}, fmt.Errorf("目标分片未启用选举或无法读取注册质押额")
	}
	return r.Result.Config.MinSelfStake, nil
}

func (s *server) systemQuote(ctx context.Context, state wallet.SystemState, f wallet.SystemFunction, params []json.RawMessage) (asset.Amount, error) {
	switch f.Quote {
	case "":
		return asset.Amount{}, nil
	case "GetCreateFee":
		return state.Fee, nil
	case "GetElection.config.minSelfStake":
		for i, p := range f.Inputs {
			if p.Format != "destination" {
				continue
			}
			var data string
			if json.Unmarshal(params[i], &data) != nil {
				data = string(params[i])
			}
			shard, err := strconv.ParseUint(data, 10, 64)
			if err != nil {
				return asset.Amount{}, err
			}
			if shard == 0 {
				shard = state.Shard
			}
			return s.bond(ctx, shard)
		}
	}
	return asset.Amount{}, fmt.Errorf("无法获取系统报价")
}
