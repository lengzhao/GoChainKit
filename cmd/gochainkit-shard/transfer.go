package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	sc "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	api "github.com/lengzhao/GoChainKit/internal/transferapi"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

func (g *Gateway) transfer(w http.ResponseWriter, r *http.Request) {
	origin, ok := g.shardID(w, r.PathValue("origin"))
	if !ok {
		return
	}
	tx := strings.ToLower(r.PathValue("tx"))
	if id, e := hex.DecodeString(tx); e != nil || len(id) != sc.HashSize {
		gatewayError(w, 400, "invalid_tx", "expected a 32-byte transaction ID")
		return
	}
	s := api.TransferStatus{Origin: origin, Tx: tx, Status: api.TransferIncomplete}
	g.lookupTransfer(r.Context(), &s)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s)
}

func readHeader(ctx context.Context, c *neighbor.Client, shard uint64, id core.ID) (composed.Envelope, error) {
	raw, e := c.Block(ctx, shard, id)
	if e != nil {
		return composed.Envelope{}, e
	}
	b, e := composed.DecodeNeighbor(raw)
	if e != nil || b.ID() != id {
		return composed.Envelope{}, fmt.Errorf("invalid neighbor header")
	}
	return b, nil
}

// The local height endpoint returns the canonical ID and its snapshot head
// together. Read finality from that exact head, never a later chain tip.
func canonical(ctx context.Context, c *neighbor.Client, h *api.TransferHop, height uint64) (core.ID, bool) {
	v, e := c.Height(ctx, h.Shard, height)
	if e != nil || v.Height != height || len(v.Head) != sc.HashSize {
		return "", false
	}
	h.At = hex.EncodeToString([]byte(v.Head))
	if v.HeadHeight < height {
		return "", true
	}
	if len(v.IDs) == 0 || len(v.IDs[0]) != sc.HashSize {
		return "", false
	}
	id := v.IDs[0]
	if head, e := readHeader(ctx, c, h.Shard, v.Head); e == nil && head.Header.Height == v.HeadHeight {
		if f, e := poa.HeaderFinality(head); e == nil {
			fin := f.Finalized
			h.Final = len(fin.ID) == sc.HashSize && fin.Height <= v.HeadHeight && (fin.Height > height || fin.Height == height && bytes.Equal(fin.ID, []byte(id)))
		}
	}
	return id, true
}

func (g *Gateway) lookupTransfer(ctx context.Context, s *api.TransferStatus) {
	s.Hops = []api.TransferHop{{Shard: s.Origin, Error: "source unavailable"}}
	src := &s.Hops[0]
	r, e := g.do(ctx, g.shards[s.Origin-1], "GET", "/v1/receipts/"+s.Tx, nil)
	if e != nil {
		return
	}
	if r.status == 404 {
		s.Status = api.TransferUnknown
		s.Hops = nil
		return
	}
	var rec struct {
		ID, BlockID string
		Data        []byte
	}
	if r.status != 200 || json.Unmarshal(r.body, &rec) != nil || rec.ID != s.Tx || len(rec.Data) == 0 {
		return
	}
	m, send, e := account.ReceiptEnvelope(rec.Data)
	if e != nil {
		return
	}
	if !send {
		s.Status = api.TransferUnknown
		s.Hops = nil
		return
	}
	if m.Platform != g.mf.PlatformID() || m.Origin != s.Origin || hex.EncodeToString(m.OriginTx[:]) != s.Tx {
		return
	}
	t, e := sc.DecodeTransfer(m.Payload)
	if e != nil {
		return
	}
	s.Amount, s.Dst = t.Amount, m.Dst
	if m.NextHop != m.Dst || !slices.Contains(g.mf.Neighbors(s.Origin), m.Dst) {
		src.Error = "only adjacent transfers are supported"
		return
	}

	raw, e := hex.DecodeString(rec.BlockID)
	if e != nil || len(raw) != sc.HashSize {
		return
	}
	id := core.ID(raw)
	c, e := neighbor.NewClient(r.node, g.http)
	if e != nil {
		return
	}
	b, e := readHeader(ctx, c, s.Origin, id)
	if e != nil {
		return
	}
	height := b.Header.Height
	current, ok := canonical(ctx, c, src, height)
	if !ok {
		return
	}
	if current != id {
		src.Error = ""
		src.Conflict = "source block changed"
		src.Final = false
		return
	}
	src.Error = ""
	src.Role = "sent"
	src.Verified = true
	src.Found = true
	src.Block = rec.BlockID
	src.Slot, src.ActualSlot, src.Height = height, height, height
	// All manifest shards currently activate at slot zero.
	s.Hops = append(s.Hops, api.TransferHop{Shard: m.Dst, Slot: height + g.mf.Delay(), Error: "destination unavailable"})
	dst := &s.Hops[1]
	if dst.Slot < height {
		return
	}
	u := g.shards[m.Dst-1]
	start := int(u.next.Load())
	for i := range u.nodes {
		d, e := neighbor.NewClient(u.nodes[(start+i)%len(u.nodes)], g.http)
		if e != nil {
			continue
		}
		target, ok := canonical(ctx, d, dst, dst.Slot)
		if !ok {
			continue
		}
		if target == "" {
			dst.Error = ""
			dst.Final = false
			s.Status = api.TransferInFlight
			return
		}
		block, e := readHeader(ctx, d, m.Dst, target)
		if e != nil || block.Header.Height != dst.Slot || len(block.Header.Links) != sc.Directions {
			dst.Final = false
			continue
		}
		// Canonical execution consumes the entire referenced list before user
		// transactions. A different source fork at the same slot proves no credit.
		dst.Error = ""
		for dir, link := range block.Header.Links {
			n, exists := sc.Neighbor(m.Dst, dir)
			if exists && n == s.Origin && link != nil && bytes.Equal(link.Ref, raw) {
				dst.Role = "credited"
				dst.Block = hex.EncodeToString([]byte(target))
				dst.Height, dst.ActualSlot = dst.Slot, dst.Slot
				dst.Verified, dst.Found = true, true
				s.Status, s.Final = api.TransferCredited, s.Hops[0].Final && dst.Final
				return
			}
		}
		dst.Final = false
		dst.Conflict = "destination references another source block"
		return
	}
}
