package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	q "github.com/lengzhao/GoChainKit/cap/query/account"
	accountclient "github.com/lengzhao/GoChainKit/client/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/common/asset"
)

type function struct {
	Name   string
	View   bool
	Inputs []struct{ Name, Type string }
}
type contractPage struct {
	Systems                                                           []nativeEntry
	Native                                                            *nativeEntry
	Finality                                                          *gateway.Finality
	IDs                                                               []string
	Catalog                                                           *catalogPage
	Index                                                             bool
	Title, Address, Shard, At, Error, Source, Method, Result, Display string
	Height                                                            uint64
	Contract                                                          *q.Source

	ABI    json.RawMessage `json:"-"`
	HasABI bool
	Views  []function
}

func validHash(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 64 && err == nil
}

func (app *explorer) contracts(w http.ResponseWriter, r *http.Request) {
	id, ok := selectedShard(r)
	if !ok {
		http.Error(w, "invalid shard", 400)
		return
	}
	rd := app.reader(id)
	v := r.URL.Query()
	p := contractPage{Title: "源码合约", Shard: id, Address: strings.ToLower(strings.TrimSpace(v.Get("address")))}
	render := func(status int, msg string) {
		p.Error = msg
		if p.At != "" && p.Native == nil {
			p.Finality = rd.finality(r.Context(), id, p.Height, p.At)
		}
		if status == 200 && r.Method == "GET" {
			p.IDs = app.shardIDs(r.Context())
		}
		p.HasABI = len(p.ABI) > 0
		respond(w, r, status, "contracts", p)
	}
	p.Address = strings.TrimPrefix(p.Address, "contract_")
	explicit := v.Has("shard")
	v.Del("shard")
	if r.Method == "GET" && !v.Has("address") && (len(v) == 0 || (len(v) == 1 && v.Has("page"))) {
		p.Title, p.Index = "合约", true
		p.Systems = rd.nativeForms(r.Context(), id)
		n := 1
		if v.Has("page") {
			var err error
			n, err = strconv.Atoi(v.Get("page"))
			if err != nil || n < 1 {
				render(400, "页码无效")
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		list, err := rd.catalogForShard(ctx, n)
		if err != nil {
			render(502, "合约列表暂不可用，请稍后刷新")
			return
		}
		list.statuses(ctx, rd)
		p.Catalog = &list
		render(200, "")
		return
	}

	if r.Method == "GET" && explicit && v.Has("address") && !v.Has("at") {
		entries := nativeDirectory()
		if v.Get("download") != "abi" {
			entries = rd.nativeForms(r.Context(), id)
		}
		for _, entry := range entries {
			if entry.Address == p.Address {
				if v.Get("download") == "abi" {
					w.Header().Set("Content-Disposition", "attachment; filename="+entry.Address+".json")
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(entry.ABI)
					return
				}
				p.Native = &entry
				p.Title = "系统合约详情"
				if v.Has("method") {
					p.Method = v.Get("method")
					var err error
					p.At, p.Result, err = rd.nativeRead(r.Context(), entry, p.Method, v.Get("arg"))
					p.Display = displayResult(entry, p.Method, p.Result)
					if err != nil {
						render(400, err.Error())
						return
					}
				}
				render(200, "")
				return
			}
		}
	}
	at := v.Get("at")
	if !explicit || !validHash(p.Address) || (at != "" && !validHash(at)) || (at == "" && (r.Method == "POST" || v.Has("download"))) {
		render(400, "请检查分片、地址及区块锚点")
		return
	}
	shard, _ := strconv.ParseUint(id, 10, 64)
	addr, _ := asset.ParseAddress(p.Address)
	snapshot, err := accountclient.LoadContract(r.Context(), rd.get, shard, addr, at)
	if err != nil {
		render(502, "合约查询失败 · "+err.Error())
		return
	}
	p.Contract, p.Height, p.At = &snapshot.Meta, snapshot.Height, snapshot.At
	p.Source, p.ABI = string(snapshot.Source), snapshot.ABI
	if len(p.ABI) > 0 {
		var abi struct {
			Version   int
			Functions []function
		}
		if json.Unmarshal(p.ABI, &abi) != nil || abi.Version != 3 {
			p.ABI = nil
			render(502, "ABI 无效")
			return
		}
		if v.Get("download") == "abi" {
			w.Header().Set("Content-Disposition", "attachment; filename="+p.Address+".json")
			w.Header().Set("Content-Type", "application/json")
			w.Write(p.ABI)
			return
		}
		for _, f := range abi.Functions {
			if f.View {
				p.Views = append(p.Views, f)
			}
		}
	}
	if r.Method == "POST" {
		r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
		if r.ParseForm() != nil {
			render(400, "表单无效")
			return
		}
		p.Method = r.PostForm.Get("method")
		arity := -1
		for _, f := range p.Views {
			if f.Name == p.Method {
				arity = len(f.Inputs)
				break
			}
		}
		params := make([]json.RawMessage, 0)
		for _, s := range r.PostForm["param"] {
			params = append(params, json.RawMessage(s))
		}
		if len(params) != arity {
			render(400, "方法不可只读调用或参数数量错误")
			return
		}
		body, err := json.Marshal(map[string]any{"address": p.Address, "method": p.Method, "params": params, "gasLimit": 1000000})
		if err != nil {
			render(400, "参数必须是 JSON 值")
			return
		}
		api := rd.api
		api.HTTP = &http.Client{Transport: api.HTTP.Transport, Timeout: 40 * time.Second}
		var out struct {
			At     string
			Result q.Receipt
			Value  json.RawMessage
		}
		if err = api.Request(r.Context(), http.MethodPost, rd.path+"contracts/query?at="+p.At, json.RawMessage(body), &out); err != nil {
			render(502, err.Error())
			return
		}
		if out.At != p.At {
			render(502, "响应或锚点不匹配")
			return
		}
		if out.Result.Status != "success" {
			render(502, "调用失败 "+out.Result.Status)
			return
		}
		p.Result = string(out.Value)
		if p.Result == "" {
			p.Result = "null"
		}
	}
	render(200, "")
}
