package main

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
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	accountapi "github.com/lengzhao/GoChainKit/api/http/account"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/shard"
)

// Gateway routes client requests to the owning shard (docs/sharding/protocol.md
// D4–D8). It holds no keys and no state: transactions are routed by their
// signed Shard field, account and fee queries by an explicit ?shard=, and no
// shard is ever derived from an address. Every shard's own API is reachable
// under /v1/shards/{id}/. Within a shard it fails over between members on
// transport errors only; node answers (including 4xx) are passed through.
type Gateway struct {
	mf     *shard.Manifest
	shards []*upstream
	http   *http.Client
}

type upstream struct {
	id    uint32
	nodes []string
	next  atomic.Uint32 // member to try first
}

// maxGatewayBody fits a base64 deploy transaction of
// account.MaxContractTransactionBytes.
const maxGatewayBody = 5 << 20

func NewGateway(mf *shard.Manifest, endpoints [][]string, c *http.Client) (*Gateway, error) {
	if int(mf.ShardCount) != len(endpoints) {
		return nil, fmt.Errorf("gateway needs endpoints for all %d shards", mf.ShardCount)
	}
	g := &Gateway{mf: mf, http: c}
	for i, nodes := range endpoints {
		if len(nodes) == 0 {
			return nil, fmt.Errorf("shard %d has no endpoints", i)
		}
		g.shards = append(g.shards, &upstream{id: uint32(i), nodes: nodes})
	}
	return g, nil
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/shards", g.list)
	mux.HandleFunc("GET /v1/shards/{id}/{path...}", g.perShard)
	mux.HandleFunc("GET /v1/accounts/{address}", g.account)
	mux.HandleFunc("GET /v1/fees", g.fees)
	mux.HandleFunc("POST /v1/transactions", g.submit)
	mux.HandleFunc("GET /v1/transactions/{id}", g.transaction)
	mux.HandleFunc("GET /v1/transfers/{origin}/{tx}", g.transfer)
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
func (g *Gateway) do(ctx context.Context, u *upstream, method, path string, body []byte) (*reply, error) {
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

func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, s uint32, method, path string, body []byte) {
	rep, e := g.do(r.Context(), g.shards[s], method, path, body)
	if e != nil {
		gatewayError(w, http.StatusBadGateway, "shard_unavailable", e.Error())
		return
	}
	writeReply(w, s, rep)
}

func writeReply(w http.ResponseWriter, s uint32, rep *reply) {
	if ct := rep.header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Shard", strconv.FormatUint(uint64(s), 10))
	w.WriteHeader(rep.status)
	_, _ = w.Write(rep.body)
}

func (g *Gateway) shardID(w http.ResponseWriter, raw string) (uint32, bool) {
	v, e := strconv.ParseUint(raw, 10, 32)
	if e != nil || v >= uint64(g.mf.ShardCount) {
		gatewayError(w, http.StatusNotFound, "unknown_shard", fmt.Sprintf("platform has %d shards", g.mf.ShardCount))
		return 0, false
	}
	return uint32(v), true
}

func withQuery(path string, r *http.Request) string {
	if r.URL.RawQuery != "" {
		return path + "?" + r.URL.RawQuery
	}
	return path
}

// perShard exposes one shard's read API: /v1/shards/1/chain/head → /v1/chain/head.
func (g *Gateway) perShard(w http.ResponseWriter, r *http.Request) {
	s, ok := g.shardID(w, r.PathValue("id"))
	if !ok {
		return
	}
	g.forward(w, r, s, "GET", withQuery("/v1/"+r.PathValue("path"), r), nil)
}

// queryShard reads the required ?shard= parameter (protocol.md D4: queries
// name their chain explicitly). A missing parameter is an error, never 0.
func (g *Gateway) queryShard(w http.ResponseWriter, r *http.Request) (uint32, bool) {
	q := r.URL.Query()
	if !q.Has("shard") {
		gatewayError(w, http.StatusBadRequest, "shard_required", "query needs ?shard=<id>: accounts and fees are per chain")
		return 0, false
	}
	v, e := strconv.ParseUint(q.Get("shard"), 10, 32)
	if e != nil || q.Get("shard") != strconv.FormatUint(v, 10) {
		gatewayError(w, http.StatusBadRequest, "invalid_input", "shard must be a decimal shard ID")
		return 0, false
	}
	return g.shardID(w, q.Get("shard"))
}

// account reads (shard, address) from that shard: balance and nonce of one
// chain's account. The same address on another shard is another account.
func (g *Gateway) account(w http.ResponseWriter, r *http.Request) {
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

// fees answers one shard's fee table from the manifest (protocol.md 各链独立
// 定价): the initial entry, in force from height 0.
func (g *Gateway) fees(w http.ResponseWriter, r *http.Request) {
	s, ok := g.queryShard(w, r)
	if !ok {
		return
	}
	sh, e := g.mf.Shard(s)
	if e != nil {
		gatewayError(w, http.StatusNotFound, "unknown_shard", e.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Shard", strconv.FormatUint(uint64(s), 10))
	_ = json.NewEncoder(w).Encode(map[string]any{"shard": s, "from": 0, "fees": sh.Fees})
}

// submit routes an account transaction to tx.Shard. Signature and the full
// D6 rule are checked by the shard; the gateway only needs the routing field.
// A node that still answers 421 (stale manifest) is retried once on the
// shard it names.
func (g *Gateway) submit(w http.ResponseWriter, r *http.Request) {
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
		e = jsoncodec.Canonical(data, &tx)
	}
	if e != nil {
		gatewayError(w, http.StatusBadRequest, "invalid_input", "data must be a canonical account transaction")
		return
	}
	// The signed Shard is the only routing input (protocol.md D4–D8): the
	// gateway never infers a shard from an address or rewrites a transaction.
	if tx.Shard == nil || *tx.Shard >= g.mf.ShardCount {
		gatewayError(w, http.StatusUnprocessableEntity, "invalid_transaction", "transaction needs a shard of this platform")
		return
	}
	s := *tx.Shard
	rep, e := g.do(r.Context(), g.shards[s], "POST", "/v1/transactions", body)
	if e != nil {
		gatewayError(w, http.StatusBadGateway, "shard_unavailable", e.Error())
		return
	}
	writeReply(w, s, rep)
}

// transaction looks a transaction up on ?shard=k, or on every shard.
func (g *Gateway) transaction(w http.ResponseWriter, r *http.Request) {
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
			writeReply(w, uint32(i), rep)
			return
		}
	}
	gatewayError(w, http.StatusNotFound, "not_found", "transaction not found on any reachable shard")
}

// ShardStatus is one row of GET /v1/shards.
type ShardStatus struct {
	ID        uint32   `json:"id"`
	Network   string   `json:"network"`
	Endpoints []string `json:"endpoints"`
	Reachable bool     `json:"reachable"`
	Node      string   `json:"node,omitempty"`
	Chain     string   `json:"chain,omitempty"`
	Head      any      `json:"head,omitempty"`
	Error     string   `json:"error,omitempty"`
}

func (g *Gateway) list(w http.ResponseWriter, r *http.Request) {
	out := make([]ShardStatus, len(g.shards))
	var wg sync.WaitGroup
	for i, u := range g.shards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := ShardStatus{ID: u.id, Network: g.mf.Network(u.id), Endpoints: u.nodes}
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
			chain, e := parseChain(node.Protocol.Version)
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
	_ = json.NewEncoder(w).Encode(map[string]any{"platform": hexID(g.mf), "shardCount": g.mf.ShardCount, "shards": out})
}

func runGateway(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("gateway", flag.ContinueOnError)
	layoutPath := f.String("network", "data/shardnet/network.json", "network.json from init (manifest path and member APIs)")
	listen := f.String("listen", "127.0.0.1:8000", "HTTP listen address")
	if e := f.Parse(args); e != nil {
		return e
	}
	raw, e := os.ReadFile(*layoutPath)
	if e != nil {
		return e
	}
	var layout Layout
	if e = json.Unmarshal(raw, &layout); e != nil {
		return e
	}
	mf, e := shard.Load(layout.Manifest)
	if e != nil {
		return e
	}
	if hexID(mf) != layout.PlatformID || len(layout.Shards) != int(mf.ShardCount) {
		return fmt.Errorf("network.json does not match %s", layout.Manifest)
	}
	endpoints := make([][]string, len(layout.Shards))
	for i, s := range layout.Shards {
		for _, n := range s.Nodes {
			endpoints[i] = append(endpoints[i], n.API)
		}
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
	fmt.Printf("gateway for platform %s (%d shards) on http://%s\n", layout.PlatformID, mf.ShardCount, ln.Addr())
	if e = srv.Serve(ln); !errors.Is(e, http.ErrServerClosed) {
		return e
	}
	return nil
}

// TransferHop is one shard of a tracked cross-shard message.
type TransferHop struct {
	Shard uint32 `json:"shard"`
	// Slot is when the shard must process the message on the schedule:
	// origin slot + i×K for hop i.
	Slot uint64 `json:"slot,string"`
	// Verified: the shard's record matches the message and the schedule
	// (identity, destination, amount, slot, role and next hop).
	Verified bool `json:"verified"`
	// The shard's own answer: what it recorded, read at snapshot At.
	Found      bool   `json:"found"`
	Role       string `json:"role,omitempty"`
	ActualSlot uint64 `json:"actualSlot,string,omitempty"`
	Height     uint64 `json:"height,string,omitempty"`
	Block      string `json:"block,omitempty"` // block that processed it
	Final      bool   `json:"final"`
	At         string `json:"at,omitempty"`
	// Conflict explains a record that does not match; Error a failed read.
	Conflict string `json:"conflict,omitempty"`
	Error    string `json:"error,omitempty"`
}

// TransferStatus is the gateway's per-hop view of a cross-shard message.
//
// Status is unknown (the origin has no send record), in_flight (a verified
// prefix of hops, the rest not yet processed), incomplete (a hop could not
// be read or conflicts, or a later hop answered while an earlier one is
// missing) or credited (every hop verified). Final is set only when
// credited and every hop's block is final on its shard.
type TransferStatus struct {
	Origin uint32        `json:"origin"`
	Tx     string        `json:"tx"`
	Dst    uint32        `json:"dst"`
	Amount uint64        `json:"amount,string"`
	Status string        `json:"status"`
	Final  bool          `json:"final"`
	Hops   []TransferHop `json:"hops"`
}

// check compares one shard's answer with what hop i of the message must
// look like; it returns why it does not match, empty when it does.
func check(v accountapi.TransferView, origin uint32, tx string, dst uint32, amount uint64, role string, slot uint64, next uint32) string {
	switch {
	case v.Origin != origin || !strings.EqualFold(v.Tx, tx):
		return fmt.Sprintf("record of another message %d/%s", v.Origin, v.Tx)
	case v.Role != role:
		return fmt.Sprintf("role %q, want %q", v.Role, role)
	case v.Dst != dst:
		return fmt.Sprintf("destination %d, want %d", v.Dst, dst)
	case v.Amount != amount:
		return fmt.Sprintf("amount %d, want %d", v.Amount, amount)
	case v.Slot != slot:
		return fmt.Sprintf("processed at slot %d, scheduled %d (another branch)", v.Slot, slot)
	case v.NextHop != next:
		return fmt.Sprintf("next hop %d, want %d", v.NextHop, next)
	}
	return ""
}

// transfer tracks message (origin, tx) along its route (cross-shard.md
// D10/D12): the origin's send record gives the signed destination, amount
// and send slot; the tree path and K give every hop and its slot; each shard
// answers from its own canonical state and every answer is checked against
// that schedule. The gateway decides nothing: it reports what it observed
// and claims a credit only when every hop verifies.
func (g *Gateway) transfer(w http.ResponseWriter, r *http.Request) {
	origin, ok := g.shardID(w, r.PathValue("origin"))
	if !ok {
		return
	}
	tx := r.PathValue("tx")
	if raw, e := hex.DecodeString(tx); e != nil || len(raw) != 32 {
		gatewayError(w, http.StatusBadRequest, "invalid_input", "transaction ID must be 64 hex digits")
		return
	}
	path := "/v1/transfers/" + strconv.FormatUint(uint64(origin), 10) + "/" + tx
	first, e := g.hop(r.Context(), origin, path)
	if e != nil {
		gatewayError(w, http.StatusBadGateway, "shard_unavailable", e.Error())
		return
	}
	out := TransferStatus{Origin: origin, Tx: tx, Status: "unknown", Hops: []TransferHop{observed(TransferHop{Shard: origin}, first)}}
	if !first.Found {
		writeJSON(w, out)
		return
	}
	if first.Role != "sent" || first.Dst >= g.mf.ShardCount || first.Dst == origin {
		out.Status, out.Hops[0].Conflict = "incomplete", fmt.Sprintf("origin record %q to shard %d is not a send", first.Role, first.Dst)
		writeJSON(w, out)
		return
	}
	layout, e := g.mf.Layout(origin)
	if e != nil {
		gatewayError(w, http.StatusInternalServerError, "internal", e.Error())
		return
	}
	hops, e := layout.Hops(origin, first.Dst, first.Slot)
	if e != nil {
		gatewayError(w, http.StatusInternalServerError, "internal", e.Error())
		return
	}
	out.Dst, out.Amount, out.Hops = first.Dst, first.Amount, nil
	verified, missing, broken, final := 0, false, false, true
	for i, h := range hops {
		hop := TransferHop{Shard: h.Shard, Slot: h.Slot}
		v := first
		if i > 0 {
			if v, e = g.hop(r.Context(), h.Shard, path); e != nil {
				hop.Error, broken = e.Error(), true
				out.Hops = append(out.Hops, hop)
				continue
			}
		}
		hop = observed(hop, v)
		role, next := "forwarded", uint32(0)
		switch {
		case i == 0:
			role = "sent"
		case i == len(hops)-1:
			role = "credited"
		}
		if i+1 < len(hops) {
			next = hops[i+1].Shard
		}
		switch {
		case !v.Found:
			missing = true
		case missing:
			// A later hop answered while an earlier one has no record.
			hop.Conflict, broken = "recorded while an earlier hop has no record", true
		default:
			if hop.Conflict = check(v, origin, tx, first.Dst, first.Amount, role, h.Slot, next); hop.Conflict != "" {
				broken = true
			} else {
				hop.Verified = true
				verified++
				final = final && v.Final
			}
		}
		out.Hops = append(out.Hops, hop)
	}
	switch {
	case broken:
		out.Status = "incomplete"
	case verified == len(hops):
		out.Status, out.Final = "credited", final
	default:
		out.Status = "in_flight"
	}
	writeJSON(w, out)
}

// observed copies a shard's answer onto its hop.
func observed(h TransferHop, v accountapi.TransferView) TransferHop {
	h.Found, h.At = v.Found, v.At
	if v.Found {
		h.Role, h.ActualSlot, h.Height, h.Block, h.Final = v.Role, v.Slot, v.Height, v.Block, v.Final
	}
	return h
}

// hop reads one shard's record of a message.
func (g *Gateway) hop(ctx context.Context, s uint32, path string) (accountapi.TransferView, error) {
	var v accountapi.TransferView
	rep, e := g.do(ctx, g.shards[s], "GET", path, nil)
	if e != nil {
		return v, e
	}
	if rep.status != http.StatusOK {
		return v, fmt.Errorf("shard %d answered %d: %s", s, rep.status, bytes.TrimSpace(rep.body))
	}
	if e := json.Unmarshal(rep.body, &v); e != nil {
		return v, fmt.Errorf("shard %d: %w", s, e)
	}
	return v, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
