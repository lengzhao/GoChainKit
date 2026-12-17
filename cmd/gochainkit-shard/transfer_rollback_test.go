package main

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	sc "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	api "github.com/lengzhao/GoChainKit/internal/transferapi"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

// simChain is one shard's canonical chain as its nodes serve it: blocks by
// height, a head with a PoA finality record, and every block ever served
// (replaced ones stay readable by ID, as in a real store).
type simChain struct {
	shard    uint64
	byHeight map[uint64]composed.Envelope
	head     uint64
	final    uint64 // 0: nothing finalized
}

// simWorld is a two-shard network whose branches a test rewrites between
// gateway queries. Node 1 serves shard 1, node 2 serves shard 2 and its
// archive of shard 1's lists (what it consumed).
type simWorld struct {
	mu      sync.Mutex
	chains  map[uint64]*simChain
	all     map[core.ID]composed.Envelope
	lists   map[core.ID][][]byte // source block -> its list to shard 2
	receipt map[string]core.ID   // source receipt index: tx -> block
	data    []byte               // receipt data of the transfer
	down    map[uint64]bool
}

func simBlock(height uint64, salt byte) composed.Envelope {
	b := composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Height: height, Links: make([]*composed.Link, sc.Directions)}}
	b.Header.Binding[0] = salt
	return b
}

func (w *simWorld) put(shard uint64, b composed.Envelope) composed.Envelope {
	w.all[b.ID()] = b
	c := w.chains[shard]
	c.byHeight[b.Header.Height] = b
	return b
}

// source stores block (height, salt) on shard 1 sending list to shard 2.
func (w *simWorld) source(height uint64, salt byte, list []sc.Envelope) composed.Envelope {
	b := simBlock(height, salt)
	b.Header.Links[sc.Left] = &composed.Link{Out: sc.OutRoot(list0(list).Platform, 1, height, 2, list)}
	items := [][]byte{}
	for _, m := range list {
		items = append(items, m.Encode())
	}
	b = w.put(1, b)
	w.lists[b.ID()] = items
	return b
}

func list0(l []sc.Envelope) sc.Envelope {
	if len(l) == 0 {
		return sc.Envelope{}
	}
	return l[0]
}

// target stores block (height, salt) on shard 2 referencing source block ref.
func (w *simWorld) target(height uint64, salt byte, ref core.ID) composed.Envelope {
	b := simBlock(height, salt)
	b.Header.Links[sc.Parent] = &composed.Link{Ref: []byte(ref)}
	return w.put(2, b)
}

func (w *simWorld) node(id uint64) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.down[id] {
			rw.WriteHeader(503)
			return
		}
		enc := json.NewEncoder(rw)
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case len(parts) == 3 && parts[1] == "receipts":
			b, ok := w.receipt[parts[2]]
			if id != 1 || !ok {
				rw.WriteHeader(404)
				return
			}
			enc.Encode(map[string]any{"id": parts[2], "blockId": hex.EncodeToString([]byte(b)), "data": w.data})
		case len(parts) == 5 && parts[3] == "heights":
			shard, _ := strconv.ParseUint(parts[2], 10, 64)
			h, _ := strconv.ParseUint(parts[4], 10, 64)
			c := w.chains[shard]
			if shard != id {
				rw.WriteHeader(404)
				return
			}
			head := simBlock(c.head, 0xee)
			if parent, ok := c.byHeight[c.head-1]; ok {
				head.Header.Parent = []byte(parent.ID())
			}
			if c.final != 0 {
				head.Header.Finality, _ = json.Marshal(poa.Finality{Finalized: poa.Checkpoint{Height: c.final, ID: []byte(c.byHeight[c.final].ID())}})
			}
			w.all[head.ID()] = head
			v := neighbor.Candidate{Height: h, Head: head.ID(), HeadHeight: c.head}
			if b, ok := c.byHeight[h]; ok && h <= c.head {
				v.IDs = []core.ID{b.ID()}
			}
			enc.Encode(v)
		case len(parts) == 5 && parts[3] == "blocks":
			shard, _ := strconv.ParseUint(parts[2], 10, 64)
			raw, _ := hex.DecodeString(parts[4])
			b, ok := w.all[core.ID(raw)]
			if !ok {
				rw.WriteHeader(404)
				return
			}
			enc0, _ := composed.EncodeNeighbor(b)
			enc.Encode(map[string]any{"shard": shard, "hash": parts[4], "raw": enc0})
		case len(parts) == 7 && parts[5] == "outbox":
			raw, _ := hex.DecodeString(parts[4])
			items, ok := w.lists[core.ID(raw)]
			if !ok {
				rw.WriteHeader(404)
				return
			}
			enc.Encode(neighbor.Page{Block: core.ID(raw), NextHop: 2, Pages: 1, Count: uint32(len(items)), Items: items})
		default:
			rw.WriteHeader(404)
		}
	})
}

// TestAdjacentTransferAcrossRollbacks drives the real gateway through one
// transfer's life while both shards change branch: every answer must follow
// the current canonical chains, a failed read must never look like a
// revocation (error, not conflict or unknown), and a destination built on
// another source branch must never look like an arrival.
func TestAdjacentTransferAcrossRollbacks(t *testing.T) {
	mf, _, _, _ := gatewayFixture(t)
	K := mf.Delay()
	tx := strings.Repeat("cd", 32)
	m := sc.Envelope{Version: sc.EnvelopeVersion, Kind: sc.KindTransfer, Origin: 1, NextHop: 2, Dst: 2, Platform: mf.PlatformID(), Payload: sc.Transfer{Amount: assetcap.Units(50)}.Encode()}
	raw, _ := hex.DecodeString(tx)
	copy(m.OriginTx[:], raw)
	other := m
	other.OriginTx[0] ^= 1

	w := &simWorld{chains: map[uint64]*simChain{1: {shard: 1, byHeight: map[uint64]composed.Envelope{}}, 2: {shard: 2, byHeight: map[uint64]composed.Envelope{}}},
		all: map[core.ID]composed.Envelope{}, lists: map[core.ID][][]byte{}, receipt: map[string]core.ID{}, down: map[uint64]bool{},
		data: append([]byte{6}, m.Encode()...)}
	n1, n2 := httptest.NewServer(w.node(1)), httptest.NewServer(w.node(2))
	defer n1.Close()
	defer n2.Close()
	gateway := func() *httptest.Server {
		g, e := NewGateway(mf, [][]string{{n1.URL}, {n2.URL}}, http.DefaultClient)
		if e != nil {
			t.Fatal(e)
		}
		return httptest.NewServer(g.Handler())
	}
	gw := gateway()
	defer gw.Close()
	query := func(gw *httptest.Server) api.TransferStatus {
		t.Helper()
		resp, e := http.Get(gw.URL + "/v1/transfers/1/" + tx)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		var s api.TransferStatus
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&s) != nil {
			t.Fatal(resp.Status)
		}
		return s
	}
	type want struct {
		status     string
		final      bool
		blocks     []string // verified hop blocks
		err, clash [2]bool  // hop i has Error / Conflict
	}
	hexID := func(b composed.Envelope) string { return hex.EncodeToString([]byte(b.ID())) }
	check := func(step string, s api.TransferStatus, wt want) {
		t.Helper()
		var blocks []string
		for _, h := range s.Hops {
			if h.Verified {
				blocks = append(blocks, h.Block)
			}
		}
		ok := s.Status == wt.status && s.Final == wt.final && strings.Join(blocks, ",") == strings.Join(wt.blocks, ",")
		for i := range 2 {
			var h api.TransferHop
			if i < len(s.Hops) {
				h = s.Hops[i]
			}
			ok = ok && (h.Error != "") == wt.err[i] && (h.Conflict != "") == wt.clash[i]
			// Never both: a read failure is not a contradiction.
			ok = ok && !(h.Error != "" && h.Conflict != "")
		}
		if s.Status == api.TransferCredited && (s.Amount != assetcap.Units(50) || s.Dst != 2) {
			ok = false
		}
		if !ok {
			out, _ := json.MarshalIndent(s, "", " ")
			t.Fatalf("%s: got %s\nwant %+v", step, out, wt)
		}
	}
	set := func(f func()) { w.mu.Lock(); defer w.mu.Unlock(); f() }

	// 1. Sent in X@3, not yet processed: in flight.
	var X, Y, Z, T, T2 composed.Envelope
	set(func() {
		X = w.source(3, 1, []sc.Envelope{m})
		w.receipt[tx] = X.ID()
		w.chains[1].head = 5
		w.chains[2].head = 3 + K - 1
	})
	check("sent", query(gw), want{status: api.TransferInFlight, blocks: []string{hexID(X)}})

	// 2. T@3+K references X and its list carries the message: credited.
	set(func() { T = w.target(3+K, 1, X.ID()); w.chains[2].head = 3 + K + 1 })
	check("credited", query(gw), want{status: api.TransferCredited, blocks: []string{hexID(X), hexID(T)}})

	// 3. Read failures are errors, never conflicts or unknown.
	set(func() { w.down[1] = true })
	check("source down", query(gw), want{status: api.TransferIncomplete, err: [2]bool{true, false}})
	set(func() { w.down[1], w.down[2] = false, true })
	check("destination down", query(gw), want{status: api.TransferIncomplete, blocks: []string{hexID(X)}, err: [2]bool{false, true}})
	set(func() { w.down[2] = false })

	// 4. Restart: a fresh gateway (it keeps no state) answers the same.
	gw2 := gateway()
	a, b := query(gw), query(gw2)
	gw2.Close()
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Fatalf("restarted gateway differs:\n%s\n%s", ja, jb)
	}

	// 5. Source reorg: X@3 replaced by X2 without the transfer while the
	// receipt index still names X. The source hop conflicts; no arrival.
	set(func() { w.source(3, 2, []sc.Envelope{other}) })
	check("source replaced, stale index", query(gw), want{status: api.TransferIncomplete, clash: [2]bool{true, false}})
	// The index catches up: the transaction is on no canonical block.
	set(func() { delete(w.receipt, tx) })
	check("source rolled back", query(gw), want{status: api.TransferUnknown})

	// 6. Re-included in Y@5; the destination has not reached 5+K.
	set(func() {
		Y = w.source(5, 3, []sc.Envelope{m})
		w.receipt[tx] = Y.ID()
		w.chains[1].head = 7
	})
	check("re-included", query(gw), want{status: api.TransferInFlight, blocks: []string{hexID(Y)}})

	// 7. The destination's 5+K references another source block Z (its
	// branch follows another source fork): a conflict, never an arrival.
	set(func() {
		Z = w.source(5, 4, []sc.Envelope{other})
		w.chains[1].byHeight[5] = Y // Y stays canonical on the source
		T2 = w.target(5+K, 2, Z.ID())
		w.chains[2].head = 5 + K + 1
	})
	check("destination on another fork", query(gw), want{status: api.TransferIncomplete, blocks: []string{hexID(Y)}, clash: [2]bool{false, true}})

	// 8. The destination now references Y, but its providers serve a list
	// that does not hash to Y's committed out root: that proves nothing
	// either way, so it is a read error, not a conflict.
	set(func() {
		T2 = w.target(5+K, 3, Y.ID())
		w.lists[Y.ID()] = [][]byte{other.Encode()}
	})
	check("list without the message", query(gw), want{status: api.TransferIncomplete, blocks: []string{hexID(Y)}, err: [2]bool{false, true}})

	// 9. The real list: credited again on the new branches, then final
	// once both heads' finality covers the processing blocks.
	set(func() { w.lists[Y.ID()] = [][]byte{m.Encode()} })
	check("re-credited", query(gw), want{status: api.TransferCredited, blocks: []string{hexID(Y), hexID(T2)}})
	set(func() { w.chains[1].final = 5 })
	check("source final only", query(gw), want{status: api.TransferCredited, blocks: []string{hexID(Y), hexID(T2)}})
	set(func() { w.chains[2].final = 5 + K })
	check("final", query(gw), want{status: api.TransferCredited, final: true, blocks: []string{hexID(Y), hexID(T2)}})

}
