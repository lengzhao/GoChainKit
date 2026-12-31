package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/model/system"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
)

type nativeMethod struct {
	Name, Kind, Param, Action, Disabled, Requires, Governor string
	Read                                                    bool
}
type nativeEntry struct {
	ABI                        wallet.SystemABI
	Name, Address, Scope, File string
	Methods                    []nativeMethod
}

// The registry describes protocol methods, not their availability at a given head.
func nativeDirectory() []nativeEntry {
	entries := map[system.SystemContract]*nativeEntry{
		system.ShardManager:    {Name: "分片管理 · ShardManager", Scope: "根片按配置启用", File: "system/management.go"},
		system.Election:        {Name: "选举 · Election", Scope: "按分片配置启用", File: "system/vault.go"},
		system.Treasury:        {Name: "国库 · Treasury", Scope: "各分片", File: "system/native_treasury.go"},
		system.Governance:      {Name: "治理 · Governance", Scope: "根片", File: "system/native_governance.go"},
		system.CrossShard:      {Name: "跨片 · CrossShard", Scope: "跨片网络", File: "system/cross_shard.go"},
		system.Asset:           {Name: "资产 · Asset", Scope: "各分片", File: "system/asset.go"},
		system.ContractManager: {Name: "合约管理 · ContractManager", Scope: "按合约引擎配置启用", File: "account/contract.go"},
	}
	var result []nativeEntry
	for id, e := range entries {
		e.ABI = wallet.NativeABI(id.Address())
		e.Address = e.ABI.Address
		for _, f := range e.ABI.Functions {
			m := nativeMethod{Name: f.Name, Kind: "写入", Action: f.Action, Read: f.View}
			if f.View {
				m.Kind = "只读"
				if len(f.Inputs) > 0 {
					m.Param = f.Inputs[0].Name
				}
			} else if m.Action == "" {
				m.Action = "call"
			}
			e.Methods = append(e.Methods, m)
		}

		result = append(result, *e)
	}
	slices.SortFunc(result, func(a, b nativeEntry) int { return strings.Compare(a.Address, b.Address) })
	return result
}

// Only registered views can reach the gateway. BalanceOf is a ledger view and
// uses the account snapshot API because the native HTTP reader excludes it.
func (rd reader) nativeRead(ctx context.Context, e nativeEntry, method, arg string) (string, string, error) {
	i := slices.IndexFunc(e.Methods, func(m nativeMethod) bool { return m.Read && m.Name == method })
	if i < 0 {
		return "", "", fmt.Errorf("该方法不支持公开只读调用")
	}
	path := "system/" + e.Address + "/" + method
	switch method {
	case "GetShard":
		n, err := strconv.ParseUint(arg, 10, 64)
		if err != nil || n == 0 {
			return "", "", fmt.Errorf("请输入正整数分片编号")
		}
		path += "?id=" + strconv.FormatUint(n, 10)
	case "BalanceOf":
		arg = strings.ToLower(strings.TrimSpace(arg))
		if !validHash(arg) {
			return "", "", fmt.Errorf("请输入 64 位十六进制账户地址")
		}
		path = "accounts/" + arg
	default:
		if arg != "" {
			return "", "", fmt.Errorf("该方法无需参数")
		}
	}
	var out struct {
		At, Address     string
		Result, Balance json.RawMessage
	}
	if err := rd.get(ctx, path, &out); err != nil || !validHash(out.At) {
		return "", "", fmt.Errorf("当前分片无法读取该方法，请检查分片配置或稍后重试")
	}
	if method == "BalanceOf" {
		if out.Address != arg {
			return "", "", fmt.Errorf("返回的账户地址不匹配")
		}
		out.Result = out.Balance
	}
	if len(out.Result) == 0 {
		return "", "", fmt.Errorf("未返回查询结果")
	}
	return out.At, string(out.Result), nil
}

func (rd reader) nativeForms(ctx context.Context, id string) []nativeEntry {
	shard, _ := strconv.ParseUint(id, 10, 64)
	state := wallet.ReadSystemState(shard, func(path string, out any) error { return rd.api.Request(ctx, "GET", path, nil, out) })
	entries := nativeDirectory()
	for i := range entries {
		e := &entries[i]
		all := true
		for j, f := range e.ABI.Functions {
			why := state.Reason(f)
			e.Methods[j].Disabled = why
			e.Methods[j].Requires = f.Requires
			if f.Requires == "governor" && why == "需要治理账户" {
				e.Methods[j].Governor = fmt.Sprintf("%x", state.Governor)
			}
			if why == "" {
				all = false
			}
		}
		if all && len(e.Methods) > 0 {
			e.Scope = e.Methods[0].Disabled
		}
	}
	return entries
}

// Keep the exact gateway result alongside the human-readable projection.
func displayResult(e nativeEntry, method, raw string) string {
	var formats map[string]string
	for _, f := range e.ABI.Functions {
		if f.Name == method {
			formats = f.Output
		}
	}
	if len(formats) == 0 {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return ""
	}
	var walk func(string, any) any
	walk = func(k string, x any) any {
		switch formats[k] {
		case "amount", "inflow", "outflow", "burned":
			if a, err := asset.ParseAmount(fmt.Sprint(x)); err == nil {
				label := map[string]string{"inflow": "跨片流入 ", "outflow": "跨片流出 ", "burned": "已销毁 "}[formats[k]]
				return label + a.Coins() + " GCK"
			}
		case "slots":
			return fmt.Sprint(x) + " 时隙"
		case "address":
			if b, ok := x.([]any); ok && len(b) == 32 {
				raw, _ := json.Marshal(b)
				var a asset.Address
				if json.Unmarshal(raw, &a) == nil {
					return fmt.Sprintf("%x", a)
				}
			}
		}
		switch a := x.(type) {
		case map[string]any:
			for key, val := range a {
				a[key] = walk(key, val)
			}
		case []any:
			for i, val := range a {
				a[i] = walk("", val)
			}
		}
		return x
	}
	v = walk("$", v)
	if str, ok := v.(string); ok {
		return str
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}
