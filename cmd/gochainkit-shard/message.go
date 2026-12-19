package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	sc "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	api "github.com/lengzhao/GoChainKit/internal/transferapi"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

// message tracks message seq of transaction tx on origin: the source receipt
// and its canonical block, the target block K slots later that must
// reference it, and the call result in that block's state. No hop is
// trusted beyond what the shard's canonical chain shows.
func (g *Gateway) message(w http.ResponseWriter, r *http.Request) {
	origin, ok := g.shardID(w, r.PathValue("origin"))
	if !ok {
		return
	}
	tx := strings.ToLower(r.PathValue("tx"))
	if id, e := hex.DecodeString(tx); e != nil || len(id) != sc.HashSize {
		gatewayError(w, 400, "invalid_tx", "expected a 32-byte transaction ID")
		return
	}
	seq, e := strconv.ParseUint(r.PathValue("seq"), 10, 32)
	if e != nil {
		gatewayError(w, 400, "invalid_seq", "expected a message sequence number")
		return
	}
	s := api.MessageStatus{Origin: origin, Tx: tx, Seq: uint32(seq), Status: api.MessageIncomplete}
	g.lookupMessage(r.Context(), &s)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s)
}

func (g *Gateway) lookupMessage(ctx context.Context, s *api.MessageStatus) {
	s.Hops = []api.TransferHop{{Shard: s.Origin, Error: "source unavailable"}}
	src := &s.Hops[0]
	r, e := g.do(ctx, g.view().by[s.Origin], "GET", "/v1/receipts/"+s.Tx, nil)
	if e != nil {
		return
	}
	unknown := func() { s.Status, s.Hops = api.MessageUnknown, nil }
	if r.status == 404 {
		unknown()
		return
	}
	var rec struct {
		ID, BlockID string
		Data        []byte
	}
	if r.status != 200 || json.Unmarshal(r.body, &rec) != nil || rec.ID != s.Tx || len(rec.Data) == 0 {
		return
	}
	msgs, e := account.ReceiptMessages(rec.Data)
	if e != nil {
		return
	}
	if int(s.Seq) >= len(msgs) {
		unknown()
		return
	}
	m := msgs[s.Seq]
	call, e := sc.DecodeCall(m.Payload)
	if e != nil || m.Kind != sc.KindCall || m.Seq != s.Seq || m.Platform != g.view().mf.PlatformID() || m.Origin != s.Origin || hex.EncodeToString(m.OriginTx[:]) != s.Tx {
		src.Error = "not a contract call message"
		return
	}
	id := m.ID()
	s.ID, s.Dst, s.Contract = hex.EncodeToString(id[:]), m.Dst, string(account.ContractID(call.Contract))
	if m.NextHop != m.Dst || !slices.Contains(g.view().mf.Neighbors(s.Origin), m.Dst) {
		src.Error = "only adjacent calls are supported"
		return
	}
	raw, e := hex.DecodeString(rec.BlockID)
	if e != nil || len(raw) != sc.HashSize {
		return
	}
	c, e := neighbor.NewClient(r.node, g.http)
	if e != nil {
		return
	}
	b, e := readHeader(ctx, c, s.Origin, core.ID(raw))
	if e != nil {
		return
	}
	height := b.Header.Height
	current, ok := canonical(ctx, c, src, height)
	if !ok {
		return
	}
	if current != core.ID(raw) {
		src.Error, src.Conflict, src.Final = "", "source block changed", false
		return
	}
	src.Error, src.Role, src.Verified, src.Found, src.Block = "", "sent", true, true, rec.BlockID
	// Local height h of a shard is global slot Activation+h; shards
	// created by the root activate after slot zero.
	srcShard, e1 := g.view().mf.Shard(s.Origin)
	dstShard, e2 := g.view().mf.Shard(m.Dst)
	u := g.view().by[m.Dst]
	if e1 != nil || e2 != nil || u == nil {
		return
	}
	slot := height + srcShard.Activation
	src.Slot, src.ActualSlot, src.Height = slot, slot, height
	s.Hops = append(s.Hops, api.TransferHop{Shard: m.Dst, Slot: slot + g.view().mf.Delay(), Error: "destination unavailable"})
	dst := &s.Hops[1]
	if dst.Slot < dstShard.Activation {
		return
	}
	dstHeight := dst.Slot - dstShard.Activation
	// A lagging replica cannot rule out execution on a caught-up peer.
	var pendingAt string
	var reachedHeight bool
	start := int(u.next.Load())
	for i := range u.nodes {
		node := u.nodes[(start+i)%len(u.nodes)]
		d, e := neighbor.NewClient(node, g.http)
		if e != nil {
			continue
		}
		target, ok := canonical(ctx, d, dst, dstHeight)
		if !ok {
			continue
		}
		if target == "" {
			pendingAt = dst.At
			continue
		}
		reachedHeight = true
		block, e := readHeader(ctx, d, m.Dst, target)
		if e != nil || block.Header.Height != dstHeight || len(block.Header.Links) != sc.Directions {
			dst.Final = false
			continue
		}
		referenced := false
		for dir, link := range block.Header.Links {
			if n, exists := sc.Neighbor(m.Dst, dir); exists && n == s.Origin && link != nil && bytes.Equal(link.Ref, raw) {
				referenced = true
			}
		}
		dst.Error = ""
		if !referenced {
			dst.Final, dst.Conflict = false, "destination references another source block"
			return
		}
		if err := carries(ctx, []*neighbor.Client{d, c}, b, s.Origin, slot, m, g.view().mf.EdgeLimit(s.Origin, m.Dst)); err != nil {
			dst.Error, dst.Final = "source outbox not verified", false
			continue
		}
		// The consuming block's own state holds the result.
		at := hex.EncodeToString([]byte(target))
		var res struct {
			Origin uint64
			Slot   uint64
			Found  bool `json:"found"`
			api.CallResult
		}
		reply, e := g.get(ctx, node, "/v1/messages/"+s.ID+"?at="+at)
		if e != nil || reply.status != 200 || json.Unmarshal(reply.body, &res) != nil || !res.Found || res.Origin != s.Origin || res.Slot != dst.Slot ||
			!slices.Contains([]string{account.CallSuccess, account.CallFailed, account.CallOutOfGas}, res.Status) ||
			res.GasUsed > call.Gas || res.Status == account.CallOutOfGas && res.GasUsed != call.Gas {
			dst.Error, dst.Final = "result unavailable at the consuming block", false
			continue
		}
		dst.Role, dst.Block = "executed", at
		dst.Height, dst.ActualSlot = dstHeight, dst.Slot
		dst.Verified, dst.Found = true, true
		s.Result = &res.CallResult
		s.Status = api.MessageFailed
		if res.Status == account.CallSuccess {
			s.Status = api.MessageSuccess
		}
		s.Final = src.Final && dst.Final
		return
	}
	if pendingAt != "" && !reachedHeight {
		dst.At, dst.Error, dst.Final = pendingAt, "", false
		s.Status = api.MessagePending
	}
}

// get reads path from one node.
func (g *Gateway) get(ctx context.Context, node, path string) (*reply, error) {
	req, e := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(node, "/")+path, nil)
	if e != nil {
		return nil, e
	}
	resp, e := g.http.Do(req)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	if _, e := b.ReadFrom(http.MaxBytesReader(nil, resp.Body, 1<<20)); e != nil {
		return nil, e
	}
	return &reply{status: resp.StatusCode, header: resp.Header, body: b.Bytes(), node: node}, nil
}
