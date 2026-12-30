package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/nodeapi"
	"github.com/lengzhao/GoChainKit/cmd/gochainkit-shard/workspace"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/shard"
)

// Gateway routes client requests to the owning shard (docs/sharding/protocol.md
// D4–D8). It holds no keys and no state: transactions are routed by their
// signed Shard field, account and fee queries by an explicit ?shard=, and no
// shard is ever derived from an address. Every shard's own API is reachable
// under /v1/shards/{id}/. Within a shard it fails over between members on
// transport errors only; node answers (including 4xx) are passed through.
//
// Shards the root registers while it runs join the routes once the nodes
// report them adopted (Refresh, GET /v1/shards/topology).
type Gateway struct {
	refresh sync.Mutex
	routes  atomic.Pointer[routes]
}

// routes is one immutable routing table.
type routes struct {
	http   *http.Client
	mf     *shard.Manifest
	shards []*upstream // manifest order
	by     map[uint64]*upstream
}

func (g *Gateway) view() *routes { return g.routes.Load() }

type upstream struct {
	dynamic bool
	id      uint64
	nodes   []string
	next    atomic.Uint32 // member to try first
}

// maxGatewayBody fits a base64 deploy transaction of
// account.MaxContractTransactionBytes.
const maxGatewayBody = 5 << 20

func NewGateway(mf *shard.Manifest, endpoints [][]string, c *http.Client) (*Gateway, error) {
	if len(mf.Shards) != len(endpoints) {
		return nil, fmt.Errorf("gateway needs endpoints for all %d shards", len(mf.Shards))
	}
	g, r := &Gateway{}, &routes{http: c, mf: mf, by: map[uint64]*upstream{}}
	for i, nodes := range endpoints {
		id := mf.Shards[i].ID
		if len(nodes) == 0 {
			return nil, fmt.Errorf("shard %d has no endpoints", id)
		}
		u := &upstream{id: id, nodes: nodes}
		r.shards, r.by[id] = append(r.shards, u), u
	}
	g.routes.Store(r)
	return g, nil
}

// Refresh adds the shards the root's nodes report adopted from finalized
// root blocks: the gateway adopts their registrations into its manifest and
// routes to every node that serves them. Only discovered endpoints change; configured routes stay pinned.
func (g *Gateway) Refresh(ctx context.Context) ([]uint64, error) {
	g.refresh.Lock()
	defer g.refresh.Unlock()
	cur := g.view()
	root := cur.by[system.RootShard]
	if root == nil {
		return nil, fmt.Errorf("gateway has no root shard")
	}
	serving := map[uint64][]string{}
	adopted := map[uint64][]byte{}
	var errs []error
	var discoveryRoot string
	for _, node := range root.nodes {
		v, e := nodeapi.FetchTopology(ctx, cur.http, node)
		if e != nil {
			errs = append(errs, e)
			continue
		}
		if v.Platform != shard.PlatformHex(cur.mf) {
			return nil, fmt.Errorf("%s reports platform %s", node, v.Platform)
		}
		u, _ := url.Parse(node)
		for _, s := range v.Shards {
			if known := cur.by[s.ID]; s.Pending || s.Registered == nil || (known != nil && !known.dynamic) {
				continue
			}
			if old, ok := adopted[s.ID]; ok && !bytes.Equal(old, s.ParentBlock) {
				return nil, fmt.Errorf("conflicting genesis parents for shard %d", s.ID)
			}
			if known, err := cur.mf.Shard(s.ID); err == nil && !bytes.Equal(known.ParentBlock, s.ParentBlock) {
				return nil, fmt.Errorf("changed genesis parent for shard %d", s.ID)
			}
			adopted[s.ID] = s.ParentBlock
			if s.API == "" {
				continue
			}
			host, port, e := net.SplitHostPort(s.API)
			if e != nil {
				continue
			}
			if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
				host = u.Hostname()
			}
			api := "http://" + net.JoinHostPort(host, port)
			switch s.Runtime {
			case "ready":
			case "configured", "running", "":
				// Static and older nodes lack a startup notification. Only probe the
				// reporting host, and require a serving ledger before discovery.
				if host != u.Hostname() || !servesHead(ctx, cur.http, api) {
					continue
				}
			default:
				continue
			}
			if cur.by[s.ID] == nil && discoveryRoot == "" {
				discoveryRoot = node
			}
			if !slices.Contains(serving[s.ID], api) {
				serving[s.ID] = append(serving[s.ID], api)
			}
		}
	}
	if len(errs) == len(root.nodes) {
		return nil, errors.Join(errs...)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mf := cur.mf
	var discoveryErr error
	if discoveryRoot != "" {
		grown, err := discover(ctx, cur, discoveryRoot, serving, adopted)
		if err == nil {
			mf = grown
		} else {
			discoveryErr = err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A complete poll may withdraw a missing shard after a root restart.
	// Never interpret missing data from a failed poll as a withdrawal.
	changed := false
	next := &routes{http: cur.http, mf: mf, by: map[uint64]*upstream{}}
	var added []uint64
	for _, s := range mf.Shards {
		u := cur.by[s.ID]
		if u == nil {
			u = &upstream{id: s.ID, nodes: serving[s.ID], dynamic: true}
			added = append(added, s.ID)
		} else if _, reported := adopted[s.ID]; (reported || len(errs) == 0) && u.dynamic && !slices.Equal(u.nodes, serving[s.ID]) {
			u = &upstream{id: s.ID, nodes: serving[s.ID], dynamic: true}
			changed = true
		}
		next.shards, next.by[s.ID] = append(next.shards, u), u
	}
	if changed || len(added) > 0 {
		g.routes.Store(next)
	}
	return added, discoveryErr
}

func servesHead(ctx context.Context, c *http.Client, api string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/v1/chain/head", nil)
	if err != nil {
		return false
	}
	client := *c
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func discover(ctx context.Context, cur *routes, root string, serving map[uint64][]string, adopted map[uint64][]byte) (*shard.Manifest, error) {
	regs, e := nodeapi.FetchRegistry(ctx, cur.http, root)
	if e != nil {
		return nil, e
	}
	var keep []shardcap.Registration
	for _, r := range regs {
		if cur.mf.Has(r.ID) || len(serving[r.ID]) > 0 {
			r.ParentBlock = adopted[r.ID]
			keep = append(keep, r)
		}
	}
	return shard.Adopt(cur.mf, keep)
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	// Pin the snapshot for the whole request, including concurrent fan-out.
	handle := func(pattern string, serve func(*routes, http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { serve(g.view(), w, r) })
	}
	handle("GET /v1/transfers/{origin}/{tx}", (*routes).transfer)
	handle("GET /v1/messages/{id}", (*routes).messageByID)
	handle("GET /v1/messages/{origin}/{tx}/{seq}", (*routes).message)
	handle("GET /v1/shards", (*routes).list)
	handle("POST /v1/shards/{id}/contracts/query", (*routes).contractQuery)
	handle("GET /v1/shards/{id}/chain/finality/{height}", (*routes).finality)
	handle("GET /v1/shards/{id}/{path...}", (*routes).perShard)
	handle("GET /v1/accounts/{address}", (*routes).account)
	handle("GET /v1/fees", (*routes).fees)
	handle("GET /v1/fees/history", (*routes).fees)
	handle("POST /v1/fees/estimate", (*routes).fees)
	handle("POST /v1/transactions", (*routes).submit)
	handle("GET /v1/transactions/{id}", (*routes).transaction)
	return mux
}

func gatewayError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// reply is one buffered upstream answer.
type reply struct {
	status int
	header http.Header
	body   []byte
	node   string
}

// do sends to the shard's members in turn until one answers.
func (g *routes) do(ctx context.Context, u *upstream, method, path string, body []byte) (*reply, error) {
	if len(u.nodes) == 0 {
		return nil, fmt.Errorf("shard %d has no ready endpoints", u.id)
	}
	start := u.next.Load()
	var errs []error
	for i := range uint32(len(u.nodes)) {
		k := (start + i) % uint32(len(u.nodes))
		node := u.nodes[k]
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, e := http.NewRequestWithContext(ctx, method, node+path, rd)
		if e != nil {
			return nil, e
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, e := g.http.Do(req)
		if e != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			errs = append(errs, e)
			continue
		}
		data, e := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if e != nil {
			errs = append(errs, e)
			continue
		}
		u.next.Store(k)
		return &reply{status: resp.StatusCode, header: resp.Header, body: data, node: node}, nil
	}
	return nil, fmt.Errorf("shard %d unreachable: %w", u.id, errors.Join(errs...))
}

func (g *routes) forward(w http.ResponseWriter, r *http.Request, s uint64, method, path string, body []byte) {
	rep, e := g.do(r.Context(), g.by[s], method, path, body)
	if e != nil {
		gatewayError(w, http.StatusBadGateway, "shard_unavailable", e.Error())
		return
	}
	writeReply(w, s, rep)
}

func writeReply(w http.ResponseWriter, s uint64, rep *reply) {
	if ct := rep.header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Shard", strconv.FormatUint(s, 10))
	w.WriteHeader(rep.status)
	_, _ = w.Write(rep.body)
}

func (g *routes) shardID(w http.ResponseWriter, raw string) (uint64, bool) {
	v, e := strconv.ParseUint(raw, 10, 64)
	if e != nil || !g.mf.Has(v) {
		gatewayError(w, http.StatusNotFound, "unknown_shard", fmt.Sprintf("platform has shards %v", g.mf.IDs()))
		return 0, false
	}
	return v, true
}

func withQuery(path string, r *http.Request) string {
	if r.URL.RawQuery != "" {
		return path + "?" + r.URL.RawQuery
	}
	return path
}

// perShard exposes one shard's read API: /v1/shards/1/chain/head → /v1/chain/head.
func (g *routes) perShard(w http.ResponseWriter, r *http.Request) {
	s, ok := g.shardID(w, r.PathValue("id"))
	if !ok {
		return
	}
	g.forward(w, r, s, "GET", withQuery("/v1/"+r.PathValue("path"), r), nil)
}

// queryShard reads the required ?shard= parameter (protocol.md D4: queries
// name their chain explicitly). A missing parameter is an error, never 0.
func (g *routes) queryShard(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	q := r.URL.Query()
	if !q.Has("shard") {
		gatewayError(w, http.StatusBadRequest, "shard_required", "query needs ?shard=<id>: accounts and fees are per chain")
		return 0, false
	}
	v, e := strconv.ParseUint(q.Get("shard"), 10, 64)
	if e != nil || q.Get("shard") != strconv.FormatUint(v, 10) {
		gatewayError(w, http.StatusBadRequest, "invalid_input", "shard must be a decimal shard ID")
		return 0, false
	}
	return g.shardID(w, q.Get("shard"))
}

// account reads (shard, address) from that shard: balance and nonce of one
// chain's account. The same address on another shard is another account.
func (g *routes) account(w http.ResponseWriter, r *http.Request) {
	raw, e := hex.DecodeString(r.PathValue("address"))
	if e != nil || len(raw) != 32 {
		gatewayError(w, http.StatusBadRequest, "invalid_input", "address must be 64 hex digits")
		return
	}
	s, ok := g.queryShard(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	q.Del("shard")
	path := "/v1/accounts/" + r.PathValue("address")
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	g.forward(w, r, s, "GET", path, nil)
}

func (g *routes) fees(w http.ResponseWriter, r *http.Request) {
	s, ok := g.queryShard(w, r)
	if !ok {
		return
	}
	sh, e := g.mf.Shard(s)
	if e != nil {
		gatewayError(w, http.StatusNotFound, "unknown_shard", e.Error())
		return
	}
	price := account.GasPrice(sh.Fees.GasPrice)
	v := query.FeeView{Shard: s, BaseGasPrice: price, Fees: account.FeeRule{GasPrice: price}, MinGasPrice: price, MaxGasPrice: price}
	if sh.Dynamic != nil {
		path := "/v1/fees"
		at := r.URL.Query().Get("at")
		if at != "" {
			path += "?at=" + url.QueryEscape(at)
		}
		rep, err := g.do(r.Context(), g.by[s], "GET", path, nil)
		if err != nil {
			gatewayError(w, 502, "shard_unavailable", err.Error())
			return
		}
		if rep.status != 200 {
			writeReply(w, s, rep)
			return
		}
		v = query.FeeView{}
		if json.Unmarshal(rep.body, &v) != nil || v.Shard != s || !v.Dynamic || v.At == "" || at != "" && v.At != at || v.BaseGasPrice != v.Fees.GasPrice || v.MinGasPrice != sh.Dynamic.Min || v.MaxGasPrice != sh.Dynamic.Max || v.BaseGasPrice.Less(v.MinGasPrice) || v.MaxGasPrice.Less(v.BaseGasPrice) {
			gatewayError(w, 502, "invalid_fees", "invalid shard pricing snapshot")
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Shard", strconv.FormatUint(s, 10))
	if r.Method == "POST" {
		var in struct {
			Limit uint64 `json:"gasLimit,string"`
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
		if err != nil || json.Unmarshal(body, &in) != nil || in.Limit == 0 || in.Limit > account.DefaultGasSchedule.MaxGas {
			gatewayError(w, 400, "invalid_input", "valid gasLimit required")
			return
		}
		reserve, err := v.BaseGasPrice.MulUint64(in.Limit)
		if err != nil {
			gatewayError(w, 400, "invalid_input", "fee overflow")
			return
		}
		maxFee, err := v.MaxGasPrice.MulUint64(in.Limit)
		if err == nil {
			maxFee, err = asset.SuggestedCap(reserve, maxFee)
		}
		if err != nil {
			gatewayError(w, 400, "invalid_input", "fee overflow")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"shard": s, "at": v.At, "baseGasPrice": v.BaseGasPrice, "reservation": reserve, "maxFee": maxFee})
		return
	}
	if r.URL.Path != "/v1/fees/history" {
		v.History = nil
	}
	_ = json.NewEncoder(w).Encode(v)
}

// submit routes an account transaction to tx.Shard. Signature and the full
// D6 rule are checked by the shard; the gateway only needs the routing field.
// A node response of 421 is returned to the caller.
func (g *routes) submit(w http.ResponseWriter, r *http.Request) {
	body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, maxGatewayBody))
	if e != nil {
		gatewayError(w, http.StatusRequestEntityTooLarge, "too_large", e.Error())
		return
	}
	var in struct {
		Data string `json:"data"`
	}
	if e = json.Unmarshal(body, &in); e != nil {
		gatewayError(w, http.StatusBadRequest, "invalid_input", "body must be {\"data\": base64}")
		return
	}
	data, e := base64.StdEncoding.DecodeString(in.Data)
	var tx account.Transaction
	if e == nil {
		e = wirecodec.Unmarshal(data, &tx)
	}
	if e != nil {
		gatewayError(w, http.StatusBadRequest, "invalid_input", "data must be a canonical account transaction")
		return
	}
	// The signed Shard is the only routing input (protocol.md D4–D8): the
	// gateway never infers a shard from an address or rewrites a transaction.
	if tx.Shard == nil || !g.mf.Has(*tx.Shard) {
		gatewayError(w, http.StatusUnprocessableEntity, "invalid_transaction", "transaction needs a shard of this platform")
		return
	}
	s := *tx.Shard
	if tx.CrossTransfer() && (tx.Destination() == nil || !g.mf.Has(*tx.Destination()) || !shardcap.Adjacent(s, *tx.Destination())) {
		gatewayError(w, http.StatusUnprocessableEntity, "invalid_transaction", "cross-shard transfer requires an adjacent destination on this platform")
		return
	}
	rep, e := g.do(r.Context(), g.by[s], "POST", "/v1/transactions", body)
	if e != nil {
		gatewayError(w, http.StatusBadGateway, "shard_unavailable", e.Error())
		return
	}
	writeReply(w, s, rep)
}

// transaction looks a transaction up on ?shard=k, or on every shard.
func (g *routes) transaction(w http.ResponseWriter, r *http.Request) {
	path := "/v1/transactions/" + r.PathValue("id")
	if v := r.URL.Query().Get("shard"); v != "" {
		s, ok := g.shardID(w, v)
		if ok {
			g.forward(w, r, s, "GET", path, nil)
		}
		return
	}
	replies := make([]*reply, len(g.shards))
	var wg sync.WaitGroup
	for i, u := range g.shards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replies[i], _ = g.do(r.Context(), u, "GET", path, nil)
		}()
	}
	wg.Wait()
	for i, rep := range replies {
		if rep != nil && rep.status == http.StatusOK {
			writeReply(w, g.shards[i].id, rep)
			return
		}
	}
	gatewayError(w, http.StatusNotFound, "not_found", "transaction not found on any reachable shard")
}

func (g *routes) list(w http.ResponseWriter, r *http.Request) {
	out := make([]query.ShardStatus, len(g.shards))
	var wg sync.WaitGroup
	for i, u := range g.shards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := query.ShardStatus{Publication: account.PublicationProfile(g.mf.Contracts.SourceWindow), ID: u.id, Network: g.mf.Network(u.id), Endpoints: u.nodes}
			if sh, err := g.mf.Shard(u.id); err == nil {
				st.DynamicFee = sh.Dynamic != nil
				st.SPCTransfers = sh.SPCTransfers
			}
			defer func() { out[i] = st }()
			rep, e := g.do(r.Context(), u, "GET", "/v1/node", nil)
			if e == nil && rep.status != http.StatusOK {
				e = fmt.Errorf("%s: /v1/node %d", rep.node, rep.status)
			}
			if e != nil {
				st.Error = e.Error()
				return
			}
			var node struct {
				Protocol struct{ Version, Network string } `json:"protocol"`
			}
			_ = json.Unmarshal(rep.body, &node)
			if node.Protocol.Network != st.Network {
				st.Error = fmt.Sprintf("%s serves %q", rep.node, node.Protocol.Network)
				return
			}
			chain, e := nodeapi.ParseChain(node.Protocol.Version)
			if e != nil {
				st.Error = e.Error()
				return
			}
			st.Reachable, st.Node, st.Chain = true, rep.node, hex.EncodeToString([]byte(chain))
			if head, e := g.do(r.Context(), u, "GET", "/v1/chain/head", nil); e == nil && head.status == http.StatusOK {
				var h map[string]any
				if json.Unmarshal(head.body, &h) == nil {
					delete(h, "data")
					st.Head = h
				}
			}
		}()
	}
	wg.Wait()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"platform": shard.PlatformHex(g.mf), "shardCount": len(g.mf.Shards), "shards": out})
}

func runGateway(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("gateway", flag.ContinueOnError)
	layoutPath := f.String("network", "data/shardnet/network.json", "network.json from init (manifest path and member APIs)")
	listen := f.String("listen", "127.0.0.1:8000", "HTTP listen address")
	refresh := f.Duration("refresh", 2*time.Second, "how often to read the root nodes' adopted topology for new shards")
	if e := f.Parse(args); e != nil {
		return e
	}
	raw, e := os.ReadFile(*layoutPath)
	if e != nil {
		return e
	}
	var layout workspace.Layout
	if e = json.Unmarshal(raw, &layout); e != nil {
		return e
	}
	mf, e := shard.Load(layout.Manifest)
	if e != nil {
		return e
	}
	if shard.PlatformHex(mf) != layout.PlatformID || len(layout.Shards) != len(mf.Shards) {
		return fmt.Errorf("network.json does not match %s", layout.Manifest)
	}
	endpoints := make([][]string, len(layout.Shards))
	for i, s := range layout.Shards {
		if s.ID != mf.Shards[i].ID {
			return fmt.Errorf("unexpected shard %d at index %d", s.ID, i)
		}
		endpoints[i] = layout.APIs(s.ID)
	}
	g, e := NewGateway(mf, endpoints, &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 16, DialContext: (&net.Dialer{Timeout: time.Second}).DialContext}})
	if e != nil {
		return e
	}
	ln, e := net.Listen("tcp", *listen)
	if e != nil {
		return e
	}
	srv := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	fmt.Printf("gateway for platform %s (%d shards) on http://%s\n", layout.PlatformID, len(mf.Shards), ln.Addr())
	go func() {
		t := time.NewTicker(*refresh)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if added, e := g.Refresh(ctx); len(added) > 0 {
				fmt.Printf("gateway: routes added for shards %v\n", added)
			} else if e != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "gateway: topology refresh: %v\n", e)
			}
		}
	}()
	if e = srv.Serve(ln); !errors.Is(e, http.ErrServerClosed) {
		return e
	}
	return nil
}

func (g *routes) contractQuery(w http.ResponseWriter, r *http.Request) {
	id, ok := g.shardID(w, r.PathValue("id"))
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil {
		gatewayError(w, 400, "invalid_input", "invalid query body")
		return
	}
	// A cold view may rebuild the package within the node's 30s request
	// deadline. Share one budget across members, including response reads.
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	queryRoutes := *g
	client := *g.http
	client.Timeout = 0 // ctx bounds the entire operation
	queryRoutes.http = &client
	queryRoutes.forward(w, r.WithContext(ctx), id, "POST", withQuery("/v1/contracts/query", r), body)
}
