package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	q "github.com/lengzhao/GoChainKit/cap/query/account"
)

type function struct {
	Name   string
	View   bool
	Inputs []struct{ Name, Type string }
}
type contractPage struct {
	IDs                                                      []string
	Catalog                                                  *catalogPage
	Index                                                    bool
	Title, Address, Shard, At, Error, Source, Method, Result string
	Height                                                   uint64
	Contract                                                 *q.Source
	CanQuery                                                 bool
	ABI                                                      json.RawMessage `json:"-"`
	HasABI                                                   bool
	Views                                                    []function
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

	at := v.Get("at")
	if !explicit || !validHash(p.Address) || (at != "" && !validHash(at)) || (at == "" && (r.Method == "POST" || v.Has("download"))) {
		render(400, "请检查分片、地址及区块锚点")
		return
	}
	base := rd.path + "contracts/"
	fetch := func(path string, body []byte) error {
		api := rd.api
		method := http.MethodGet
		var in any
		if body != nil {
			method = http.MethodPost
			in = json.RawMessage(body)
			// Cold contract calls can take 35s. Keep short timeouts for other reads.
			api.HTTP = &http.Client{Transport: api.HTTP.Transport, Timeout: 40 * time.Second}
		}
		if at != "" {
			path += "?at=" + at
		}
		var data struct {
			At         string
			Contract   *q.Source
			Height     uint64
			CanQuery   bool
			Source     []byte
			ABI, Value json.RawMessage
			Result     struct{ Status string }
		}
		if err := api.Request(r.Context(), method, base+path, in, &data); err != nil {
			return fmt.Errorf("网关请求失败: %w", err)
		}
		if !validHash(data.At) || (at != "" && data.At != at) {
			return fmt.Errorf("响应或锚点不匹配")
		}
		switch pathName := strings.Split(path, "?")[0]; pathName {
		case p.Address:
			if data.Contract == nil || data.Contract.Address != p.Address {
				return fmt.Errorf("合约地址不匹配")
			}
			p.Contract, p.Height, p.CanQuery, p.At = data.Contract, data.Height, data.CanQuery, data.At
			at = data.At
		case p.Address + "/source":
			p.Source = string(data.Source)
		case p.Address + "/abi":
			p.ABI = data.ABI
		case "query":
			if data.Result.Status != "success" {
				return fmt.Errorf("调用失败 %s", data.Result.Status)
			}
			p.Result = string(data.Value)
			if p.Result == "" {
				p.Result = "null"
			}
		}
		return nil
	}
	if err := fetch(p.Address, nil); err != nil {
		render(502, "合约查询失败 · "+err.Error())
		return
	}
	if err := fetch(p.Address+"/source", nil); err != nil {
		render(502, err.Error())
		return
	}
	if p.Contract.Status == "Active" && p.CanQuery {
		if err := fetch(p.Address+"/abi", nil); err != nil {
			render(502, err.Error())
			return
		}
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
		if err = fetch("query", body); err != nil {
			render(502, err.Error())
			return
		}
	}
	render(200, "")
}
