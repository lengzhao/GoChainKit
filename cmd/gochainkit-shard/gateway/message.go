package gateway

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	api "github.com/lengzhao/GoChainKit/cap/query/transferapi"
	sc "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

// message tracks message seq of transaction tx on origin: the source receipt
// and its canonical block, the target block K slots later that must
// reference it, and the call result in that block's state. No hop is
// trusted beyond what the shard's canonical chain shows.
func (g *routes) message(w http.ResponseWriter, r *http.Request) {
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
	g.lookupMessage(r.Context(), &s, nil)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s)
}

type messageSource struct {
	Found                        bool
	ID, Block, Tx, ParentMessage string
	Origin                       uint64
	Seq                          uint32
	Data                         []byte
}

func (g *routes) lookupMessage(ctx context.Context, s *api.MessageStatus, transfer *api.TransferStatus) {
	g.verifyMessage(ctx, s, transfer, nil)
}

// Reuse a derived source response when lookup began with a message ID.
// Tuple lookups first try the regular transaction receipt.
func (g *routes) verifyMessage(ctx context.Context, s *api.MessageStatus, transfer *api.TransferStatus, located *reply) {
	s.Hops = []api.TransferHop{{Shard: s.Origin, Error: "source unavailable"}}
	defer func() {
		for i := range s.Hops {
			h := &s.Hops[i]
			if !h.Verified {
				h.Finality = nil
				h.Final = false
			}
		}
	}()
	src := &s.Hops[0]
	unknown := func() { s.Status, s.Hops = api.MessageUnknown, nil }
	var rec struct {
		ID, BlockID string
		Data        []byte
	}
	r := located
	var e error
	if r == nil {
		r, e = g.do(ctx, g.by[s.Origin], "GET", "/v1/receipts/"+s.Tx, nil)
		if e != nil {
			return
		}
		if r.status == 404 && transfer == nil {
			raw, err := hex.DecodeString(s.Tx)
			if err != nil || len(raw) != sc.HashSize {
				return
			}
			mid := sc.MessageID(g.mf.PlatformID(), s.Origin, [32]byte(raw), s.Seq)
			located, e = g.do(ctx, g.by[s.Origin], "GET", "/v1/messages/"+hex.EncodeToString(mid[:])+"/source", nil)
			if e != nil {
				return
			}
			r = located
		}
	}
	if r.status == 404 {
		unknown()
		return
	}
	if r.status != 200 {
		return
	}
	if located != nil {
		var loc messageSource
		if json.Unmarshal(r.body, &loc) != nil {
			return
		}
		if !loc.Found {
			unknown()
			return
		}
		if loc.Tx != s.Tx || loc.ParentMessage != s.Tx || loc.Origin != s.Origin || loc.Seq != s.Seq || len(loc.Data) == 0 {
			return
		}
		s.ParentMessage = loc.ParentMessage
		rec.ID, rec.BlockID, rec.Data = loc.ID, loc.Block, loc.Data
	} else if json.Unmarshal(r.body, &rec) != nil || rec.ID != s.Tx || len(rec.Data) == 0 {
		return
	}
	msgs, e := account.ReceiptMessages(rec.Data, g.mf.PlatformID())
	if e != nil {
		return
	}
	if int(s.Seq) >= len(msgs) {
		unknown()
		return
	}
	m := msgs[s.Seq]
	call, e := sc.DecodeCall(m.Payload)
	if e != nil || m.Seq != s.Seq || m.Platform != g.mf.PlatformID() || m.Origin != s.Origin || hex.EncodeToString(m.OriginTx[:]) != s.Tx {
		src.Error = "not a contract call message"
		return
	}
	if transfer != nil {
		method, args, err := system.ReceiverCall(m, call)
		if err != nil || method != system.Receive {
			unknown()
			return
		}
		t, err := sc.DecodeTransfer(args)
		if err != nil {
			return
		}
		transfer.Amount = t.Amount
	}
	id := m.ID()
	if located != nil && rec.ID != hex.EncodeToString(id[:]) {
		return
	}
	s.ID, s.Dst, s.Contract = hex.EncodeToString(id[:]), m.Dst, string(account.ContractID(call.Contract))
	if m.NextHop != m.Dst || !slices.Contains(g.mf.Neighbors(s.Origin), m.Dst) {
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
	current, ok := g.canonical(ctx, c, src, height)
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
	srcShard, e1 := g.mf.Shard(s.Origin)
	dstShard, e2 := g.mf.Shard(m.Dst)
	u := g.by[m.Dst]
	if e1 != nil || e2 != nil || u == nil {
		return
	}
	slot := height + srcShard.Activation
	src.Slot, src.ActualSlot, src.Height = slot, slot, height
	s.Hops = append(s.Hops, api.TransferHop{Shard: m.Dst, Slot: slot + g.mf.Delay(), Error: "destination unavailable"})
	dst := &s.Hops[1]
	if dst.Slot < slot || dst.Slot < dstShard.Activation {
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
		target, ok := g.canonical(ctx, d, dst, dstHeight)
		if !ok {
			continue
		}
		if target == "" {
			pendingAt = dst.At
			continue
		}
		reachedHeight = true
		block, e := readHeader(ctx, d, m.Dst, target)
		if e != nil || block.Header.Height != dstHeight {
			dst.Final = false
			continue
		}
		referenced := false
		for dir, link := range block.Header.NeighborRefs {
			if n, exists := sc.Neighbor(m.Dst, dir); exists && n == s.Origin && bytes.Equal(link[:], raw) {
				referenced = true
			}
		}
		dst.Error = ""
		if !referenced {
			dst.Final, dst.Conflict = false, "destination references another source block"
			return
		}
		if err := carries(ctx, []*neighbor.Client{d, c}, b, s.Origin, m, g.mf.EdgeLimit(s.Origin, m.Dst)); err != nil {
			if errors.Is(err, errNotCarried) {
				dst.Final, dst.Conflict = false, err.Error()
				return
			}
			dst.Error, dst.Final = "source outbox not verified", false
			continue
		}
		// The consuming block's own state holds the result.
		at := hex.EncodeToString([]byte(target))
		var res struct {
			At, ID string
			Found  bool `json:"found"`
			api.MessageResult
		}
		reply, e := g.get(ctx, node, "/v1/messages/"+s.ID+"?at="+at)
		if e != nil || reply.status != 200 || json.Unmarshal(reply.body, &res) != nil || !res.Found || res.At != at || res.ID != s.ID ||
			!slices.Contains([]string{account.CallSuccess, account.CallFailed, account.CallOutOfGas}, res.Status) ||
			res.GasUsed > call.Gas || res.Status == account.CallOutOfGas && res.GasUsed != call.Gas {
			dst.Error, dst.Final = "result unavailable at the consuming block", false
			continue
		}
		dst.Role, dst.Block = "executed", at
		dst.Height, dst.ActualSlot = dstHeight, dst.Slot
		dst.Verified, dst.Found = true, true
		s.Result = &res.MessageResult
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
func (g *routes) get(ctx context.Context, node, path string) (*reply, error) {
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

// A message ID is opaque. Use branch-local records only to locate the
// receipt, then verify both canonical blocks just as for a tuple lookup.
func (g *routes) messageByID(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(r.PathValue("id"))
	if raw, err := hex.DecodeString(id); err != nil || len(raw) != sc.HashSize {
		gatewayError(w, 400, "invalid_message", "expected a 32-byte message ID")
		return
	}
	by := g.by
	if hint := r.URL.Query().Get("shard"); hint != "" {
		n, ok := g.shardID(w, hint)
		if !ok {
			return
		}
		by = map[uint64]*upstream{n: g.by[n]}
	}
	s := api.MessageStatus{ID: id, Status: api.MessageUnknown}
	for shard, node := range by {
		if node == nil {
			s.Status = api.MessageIncomplete
			continue
		}
		reply, err := g.do(r.Context(), node, "GET", "/v1/messages/"+id+"/source", nil)
		var rec messageSource
		if err != nil || reply.status != 200 || json.Unmarshal(reply.body, &rec) != nil {
			s.Status = api.MessageIncomplete
			continue
		}
		if !rec.Found {
			continue
		}
		raw, err := hex.DecodeString(rec.Tx)
		if err != nil || len(raw) != sc.HashSize || g.by[rec.Origin] == nil || shard != rec.Origin {
			s.Status = api.MessageIncomplete
			continue
		}
		m := sc.Envelope{Platform: g.mf.PlatformID(), Origin: rec.Origin, OriginTx: [32]byte(raw), Seq: rec.Seq}
		mid := m.ID()
		if hex.EncodeToString(mid[:]) != id {
			s.Status = api.MessageIncomplete
			continue
		}
		s.Origin, s.Tx, s.Seq, s.Status = rec.Origin, rec.Tx, rec.Seq, api.MessageIncomplete
		if rec.ParentMessage == "" {
			reply = nil
		}
		g.verifyMessage(r.Context(), &s, nil, reply)
		break
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s)
}
