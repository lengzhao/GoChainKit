package gateway

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	api "github.com/lengzhao/GoChainKit/cap/query/transferapi"
	sc "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

func (g *routes) transfer(w http.ResponseWriter, r *http.Request) {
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
func (g *routes) canonical(ctx context.Context, c *neighbor.Client, h *api.TransferHop, height uint64) (core.ID, bool) {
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

	cp, err := g.by[h.Shard].confirmations.Update(ctx, head, func(id core.ID) (composed.Envelope, error) { return readHeader(ctx, c, h.Shard, id) })
	if err != nil {
		return "", false
	}
	h.Final = cp.Height >= height

	return id, true
}

func (g *routes) lookupTransfer(ctx context.Context, s *api.TransferStatus) {
	m := api.MessageStatus{Origin: s.Origin, Tx: s.Tx, Status: api.MessageIncomplete}
	g.lookupMessage(ctx, &m, s)
	s.MessageID, s.Dst, s.Hops = m.ID, m.Dst, m.Hops
	switch m.Status {
	case api.MessageUnknown:
		s.Status = api.TransferUnknown
	case api.MessagePending:
		s.Status = api.TransferInFlight
	case api.MessageSuccess:
		s.Status, s.Final = api.TransferCredited, m.Final
		s.Hops[1].Role = "credited"
	default:
		s.Status = api.TransferIncomplete
	}
}

// errNotCarried is a routing contradiction. Missing provider data is inconclusive.
var errNotCarried = errors.New("referenced source block does not carry this message")

// carries checks that source block b (of shard origin, already identified by
// its ID) sends the exact envelope m to m.Dst. Hash-reference blocks rely
// on the configured node's execution. Providers are tried in order; a list that is unreadable from
// all of them is an error other than errNotCarried.
func carries(ctx context.Context, providers []*neighbor.Client, b composed.Envelope, origin uint64, m sc.Envelope, limit uint64) error {
	if !sc.Adjacent(origin, m.Dst) {
		return fmt.Errorf("%w: no link to shard %d", errNotCarried, m.Dst)
	}
	want := m.Encode()
	var errs []error
	for _, p := range providers {
		items, e := neighbor.ReadOutbox(ctx, p, origin, b.ID(), m.Dst, neighbor.OutboxLimits{MaxItems: limit})
		if e != nil {
			errs = append(errs, e)
			continue
		}
		ids := map[[32]byte]bool{}
		found := false
		for _, raw := range items {
			x, e := sc.DecodeEnvelope(raw, m.Platform, origin)
			if e != nil {
				break
			}
			if x.NextHop != m.Dst || ids[x.ID()] {
				break
			}
			ids[x.ID()] = true
			found = found || bytes.Equal(x.Encode(), want)
		}
		if len(ids) != len(items) {
			// A provider serving a wrong list proves nothing; ask the next.
			errs = append(errs, fmt.Errorf("%s: invalid output list", p.Name()))
			continue
		}
		if !found {
			errs = append(errs, fmt.Errorf("%s: missing message", p.Name()))
			continue
		}
		return nil
	}
	return fmt.Errorf("message list unavailable: %w", errors.Join(errs...))
}
