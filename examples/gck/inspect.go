package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lengzhao/GoChainKit/model/system"
	kit "github.com/lengzhao/GoChainKit/wallet/account"
	gckgw "github.com/lengzhao/GoChainKit/wallet/account/gateway"
)

type methodInfo struct {
	Name   string
	View   bool
	Inputs []struct{ Name, Type, Format string }
}

// Reads use the selected snapshot. A write preview always reloads the current
// snapshot and checks that the form still describes its ABI.
func (s *server) inspect(ctx context.Context, op string, pub []byte, q *contractInput) (any, error) {
	if q == nil || q.Shard == 0 {
		return nil, errors.New("请填写合约和执行分片")
	}
	addr, err := kit.ParseAddress(q.Target)
	if err != nil {
		return nil, err
	}
	if system.IsSystemAddress(addr) {
		if op != "inspect" || q.RawDeployID != "" {
			return nil, errors.New("请在系统合约详情中查询")
		}
		abi := kit.NativeABI(addr)
		hash := abi.Hash()
		state := s.systemState(ctx, q.Shard, pub)
		for i, f := range abi.Functions {
			abi.Functions[i].Disabled = state.Reason(f)
			if f.Quote == "GetCreateFee" && !state.Fee.IsZero() {
				abi.Functions[i].Hint += " 当前建片费 " + state.Fee.Coins() + " GCK。"
			}
		}
		return object{"status": "系统合约", "methods": abi.Functions, "hash": hash, "write": enabled(q.Shard, "CALL"), "native": true}, nil
	}
	if q.RawDeployID != "" {
		if op != "inspect" || !enabled(q.Shard, "CALL") {
			return nil, errRaw
		}
		platform, err := s.gw.SigningPlatform(ctx, q.Shard)
		if err != nil {
			return nil, err
		}
		pkg, err := s.verifiedPackage(ctx, platform, pub, *q, addr)
		if err != nil {
			return nil, err
		}
		var spec struct{ Functions []methodInfo }
		if err = json.Unmarshal(pkg.data, &spec); err != nil {
			return nil, err
		}
		methods := []methodInfo{}
		for _, f := range spec.Functions {
			if !f.View {
				methods = append(methods, f)
			}
		}
		return object{"status": "已验证原包", "methods": methods, "write": true}, nil
	}
	if op == "view" && (len(q.At) != 64 || strings.Trim(q.At, "0123456789abcdef") != "") {
		return nil, errors.New("请重新导入合约")
	}
	gw := gckgw.Gateway{Base: s.gw.BaseURL, HTTP: s.gw.HTTP}
	c, err := gw.Contract(ctx, q.Shard, addr, q.At)
	if err != nil {
		return nil, err
	}
	if op == "view" {
		value, _, err := gw.Query(ctx, c, q.Gas, q.Method, q.Params...)
		if err != nil {
			return nil, err
		}
		return object{"value": value, "at": c.At}, nil
	}
	var abi struct {
		Version   int
		Functions []methodInfo
	}
	if c.Meta.Status == "Active" && (json.Unmarshal(c.ABI, &abi) != nil || abi.Version != 3) {
		return nil, errors.New("合约 ABI 无效")
	}
	return object{"source": string(c.Source), "at": c.At, "status": c.Meta.Status, "methods": abi.Functions, "hash": c.Meta.ABIHash, "write": enabled(q.Shard, "CALL")}, nil
}
