package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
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
	head, e := readHeader(ctx, c, h.Shard, v.Head)
	if e != nil || head.Header.Height != v.HeadHeight {
		return "", false
	}
	// Reject contradictions visible in the head and its immediate parent.
	matches := func(at uint64, hash core.ID) bool {
		if at > v.HeadHeight {
			return false
		}
		switch v.HeadHeight - at {
		case 0:
			return hash == v.Head
		case 1:
			return hash == core.ID(head.Header.Parent)
		}
		return true
	}
	h.Final = false
	if !matches(height, id) {
		return "", false
	}
	if len(head.Header.Finality) > 0 {
		f, err := poa.HeaderFinality(head)
		fin := f.Finalized
		if err != nil || len(fin.ID) != sc.HashSize || !matches(fin.Height, core.ID(fin.ID)) || fin.Height == height && core.ID(fin.ID) != id {
			return "", false
		}
		h.Final = fin.Height >= height
	}
	return id, true
}

func (g *Gateway) lookupTransfer(ctx context.Context, s *api.TransferStatus) {
	s.Hops = []api.TransferHop{{Shard: s.Origin, Error: "source unavailable"}}
	src := &s.Hops[0]
	r, e := g.do(ctx, g.view().by[s.Origin], "GET", "/v1/receipts/"+s.Tx, nil)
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
	if m.Platform != g.view().mf.PlatformID() || m.Origin != s.Origin || hex.EncodeToString(m.OriginTx[:]) != s.Tx {
		return
	}
	// A cross-shard registration moves its bond like a transfer; the
	// destination's outcome (registered or credited back) is its election
	// message result.
	var amount assetcap.Amount
	if m.Kind == sc.KindCandidate {
		reg, e := sc.DecodeRegistration(m.Payload)
		if e != nil {
			return
		}
		amount = reg.Amount
	} else {
		t, e := sc.DecodeTransfer(m.Payload)
		if e != nil {
			return
		}
		amount = t.Amount
	}
	s.Amount, s.Dst = amount, m.Dst
	if m.NextHop != m.Dst || !slices.Contains(g.view().mf.Neighbors(s.Origin), m.Dst) {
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
	// Local height h of a shard is global slot Activation+h; shards
	// created by the root activate after slot zero.
	srcShard, e1 := g.view().mf.Shard(s.Origin)
	dstShard, e2 := g.view().mf.Shard(m.Dst)
	if e1 != nil || e2 != nil {
		return
	}
	slot := height + srcShard.Activation
	src.Slot, src.ActualSlot, src.Height = slot, slot, height
	s.Hops = append(s.Hops, api.TransferHop{Shard: m.Dst, Slot: slot + g.view().mf.Delay(), Error: "destination unavailable"})
	dst := &s.Hops[1]
	if dst.Slot < slot || dst.Slot < dstShard.Activation {
		return
	}
	dstHeight := dst.Slot - dstShard.Activation
	u := g.view().by[m.Dst]
	// A lagging replica cannot rule out execution on a caught-up peer.
	var pendingAt string
	var reachedHeight bool
	start := int(u.next.Load())
	for i := range u.nodes {
		d, e := neighbor.NewClient(u.nodes[(start+i)%len(u.nodes)], g.http)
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
		// Canonical execution consumes the entire referenced list before user
		// transactions. A different source fork at the same slot proves no credit.
		dst.Error = ""
		referenced := false
		for dir, link := range block.Header.Links {
			n, exists := sc.Neighbor(m.Dst, dir)
			if exists && n == s.Origin && link != nil && bytes.Equal(link.Ref, raw) {
				referenced = true
			}
		}
		if !referenced {
			dst.Final = false
			dst.Conflict = "destination references another source block"
			return
		}
		// Execution evidence: the referenced source header commits the
		// complete list it sends to the destination. The destination's own
		// archive (the list it consumed) is asked first, then the source.
		switch e := carries(ctx, []*neighbor.Client{d, c}, b, s.Origin, slot, m, g.view().mf.EdgeLimit(s.Origin, m.Dst)); {
		case errors.Is(e, errNotCarried):
			dst.Final = false
			dst.Conflict = e.Error()
			return
		case e != nil:
			dst.Final = false
			dst.Error = e.Error()
			return
		}
		dst.Role = "credited"
		dst.Block = hex.EncodeToString([]byte(target))
		dst.Height, dst.ActualSlot = dstHeight, dst.Slot
		dst.Verified, dst.Found = true, true
		s.Status, s.Final = api.TransferCredited, s.Hops[0].Final && dst.Final
		return
	}
	if pendingAt != "" && !reachedHeight {
		dst.At, dst.Error, dst.Final = pendingAt, "", false
		s.Status = api.TransferInFlight
	}
}

// errNotCarried marks a referenced source block whose committed list to the
// destination does not contain the message: a contradiction, not a read
// failure.
var errNotCarried = errors.New("referenced source block does not carry this message")

// carries checks that source block b (of shard origin, already identified by
// its ID) sends envelope m in its list to m.Dst: the complete list must hash
// to the out root b's header commits for that direction, and contain m's
// exact bytes. Providers are tried in order; a list that is unreadable from
// all of them is an error other than errNotCarried.
func carries(ctx context.Context, providers []*neighbor.Client, b composed.Envelope, origin, slot uint64, m sc.Envelope, limit uint64) error {
	root := []byte(nil)
	for dir, link := range b.Header.Links {
		if n, ok := sc.Neighbor(origin, dir); ok && n == m.Dst && link != nil {
			root = link.Out
		}
	}
	if root == nil {
		return fmt.Errorf("%w: no link to shard %d", errNotCarried, m.Dst)
	}
	want := m.Encode()
	var errs []error
	for _, p := range providers {
		items, e := outbox(ctx, p, origin, b.ID(), m.Dst, limit)
		if e != nil {
			errs = append(errs, e)
			continue
		}
		msgs := make([]sc.Envelope, 0, len(items))
		found := false
		for _, raw := range items {
			x, e := sc.DecodeEnvelope(raw)
			if e != nil {
				break
			}
			msgs = append(msgs, x)
			found = found || bytes.Equal(x.Encode(), want)
		}
		if len(msgs) != len(items) || !bytes.Equal(sc.OutRoot(m.Platform, origin, slot, m.Dst, msgs), root) {
			// A provider serving a wrong list proves nothing; ask the next.
			errs = append(errs, fmt.Errorf("%s: list does not match the committed out root", p.Name()))
			continue
		}
		if !found {
			return errNotCarried
		}
		return nil
	}
	return fmt.Errorf("message list unavailable: %w", errors.Join(errs...))
}

// outbox reads every page of the list block id of shard sends to nextHop.
func outbox(ctx context.Context, c *neighbor.Client, shard uint64, id core.ID, nextHop, limit uint64) ([][]byte, error) {
	var count, pages uint32
	var items [][]byte
	for page := uint32(0); ; page++ {
		p, e := c.Outbox(ctx, shard, id, nextHop, page)
		if e != nil {
			return nil, e
		}
		if p.Block != id || p.NextHop != nextHop || p.Index != page || p.Pages == 0 {
			return nil, fmt.Errorf("%s: outbox page for another list", c.Name())
		}
		if page == 0 {
			count, pages = p.Count, p.Pages
		}
		if p.Pages != pages || p.Count != count || uint64(count) > limit || pages > max(1, count) || (count > 0 && len(p.Items) == 0) || uint64(len(items))+uint64(len(p.Items)) > uint64(count) {
			return nil, fmt.Errorf("%s: inconsistent or oversized outbox", c.Name())
		}
		for _, raw := range p.Items {
			if _, err := sc.DecodeEnvelope(raw); err != nil {
				return nil, err
			}
		}
		items = append(items, p.Items...)
		if page+1 >= p.Pages {
			if uint32(len(items)) != p.Count {
				return nil, fmt.Errorf("%s: outbox has %d of %d items", c.Name(), len(items), p.Count)
			}
			return items, nil
		}
	}
}
