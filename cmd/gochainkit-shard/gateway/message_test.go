package gateway

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	sc "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

func TestAdjacentMessageQuery(t *testing.T) {
	mf, _, _, _ := gatewayFixture(t)
	tx := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		mode, status string
		final        bool
		seq          string
	}{
		{"lagging", "success", false, "1"}, {"unknown", "unknown", false, "1"}, {"noseq", "unknown", false, "2"}, {"pending", "pending", false, "1"}, {"fork", "incomplete", false, "1"},
		{"badOrigin", "incomplete", false, "1"}, {"badStatus", "incomplete", false, "1"}, {"shortGas", "incomplete", false, "1"},
		{"revert", "incomplete", false, "1"}, {"badRoot", "incomplete", false, "1"}, {"badGas", "incomplete", false, "1"}, {"badSlot", "incomplete", false, "1"}, {"offline", "incomplete", false, "1"}, {"success", "success", false, "1"}, {"failed", "failed", false, "1"}, {"final", "success", true, "1"}, {"first", "success", false, "0"},
		{"created", "success", false, "1"},
		{"derived", "success", false, "1"}, {"wrongParent", "incomplete", false, "1"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			// created: the destination was created by the root and activates
			// at slot 2, so its local height is the slot minus 2.
			mf := mf
			var act uint64
			if tc.mode == "created" {
				grown := *mf
				grown.Shards = slices.Clone(mf.Shards)
				grown.Shards[1].Activation, act = 2, 2
				mf = &grown
			}
			var envs []sc.Envelope
			var msgs [][]byte
			for seq := range uint32(2) {
				m := sc.Envelope{Version: sc.EnvelopeVersion, Origin: 1, NextHop: 2, Dst: 2, Seq: seq, Platform: mf.PlatformID(), Payload: sc.Call{From: [32]byte{5}, Contract: [32]byte{5}, Gas: 9, Input: []byte("{}")}.Encode()}
				for i := range m.OriginTx {
					m.OriginTx[i] = 0xab
				}
				envs = append(envs, m)
				msgs = append(msgs, m.Encode())
			}
			rs := account.StatusSuccess
			if tc.mode == "revert" {
				rs = account.StatusRevert
			}
			receipt, _ := wirecodec.Marshal(account.Receipt{Status: rs, Messages: msgs})
			block := func(height uint64) composed.Envelope {
				return composed.Envelope{Header: composed.Header{Type: composed.ShardBlockType, Version: composed.ShardHeaderVersion, Binding: make([]byte, 32), Height: height, Producer: []byte{0, 0}, Parent: make([]byte, 32), Consensus: append([]byte{0, 1}, make([]byte, 32)...)}}
			}
			src := block(3)
			src.Proof = []byte{1}
			if tc.mode == "badRoot" {
				msgs[0] = []byte{1}
			}
			dst := block(3 + mf.Delay() - act)
			dst.Header.NeighborRefs[sc.Parent] = [32]byte([]byte(src.ID()))
			dst.Proof = []byte{1}
			if tc.mode == "fork" {
				dst.Header.NeighborRefs[sc.Parent][0] ^= 1
			}
			want, _ := sc.DecodeEnvelope(msgs[0], mf.PlatformID(), 1)
			if tc.seq == "1" {
				want, _ = sc.DecodeEnvelope(msgs[1], mf.PlatformID(), 1)
			}
			wantID := want.ID()
			node := func(id uint64, b composed.Envelope, behind bool) string {
				head := block(b.Header.Height + 1)
				head.Header.Parent = []byte(b.ID())
				if tc.mode == "final" || id == 1 {
					head.Proof = []byte{1}
				} else {
					head.Header.Producer = nil
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					enc := json.NewEncoder(w)
					switch {
					case strings.HasPrefix(r.URL.Path, "/v1/chain/finality/"):
						if tc.mode != "final" && id != 1 {
							http.NotFound(w, r)
							return
						}
						enc.Encode(map[string]any{"shard": id, "height": fmt.Sprint(b.Header.Height), "block": fmt.Sprintf("%x", b.ID()), "checkpointHeight": fmt.Sprint(b.Header.Height), "checkpoint": fmt.Sprintf("%x", b.ID()), "final": true})
					case id == 2 && tc.mode == "offline":
						w.WriteHeader(503)
					case r.URL.Path == "/v1/receipts/"+tx:
						if tc.mode == "unknown" || tc.mode == "derived" || tc.mode == "wrongParent" {
							w.WriteHeader(404)
							return
						}
						enc.Encode(map[string]any{"id": tx, "blockId": fmt.Sprintf("%x", src.ID()), "data": receipt})
					case strings.Contains(r.URL.Path, "/outbox/"):
						writePeer(w, neighbor.Page{Block: src.ID(), NextHop: 2, Pages: 1, Count: uint32(len(msgs)), Items: msgs})
					case r.URL.Path == "/v1/messages/"+hex.EncodeToString(wantID[:])+"/source" && id == 1 && (tc.mode == "derived" || tc.mode == "wrongParent"):
						parent := tx
						if tc.mode == "wrongParent" {
							parent = "wrong"
						}
						enc.Encode(map[string]any{"found": true, "id": hex.EncodeToString(wantID[:]), "origin": 1, "tx": tx, "parentMessage": parent, "block": fmt.Sprintf("%x", src.ID()), "seq": want.Seq, "data": receipt})
					case strings.HasPrefix(r.URL.Path, "/v1/messages/"):
						if r.URL.Path != "/v1/messages/"+hex.EncodeToString(wantID[:]) || r.URL.Query().Get("at") != fmt.Sprintf("%x", b.ID()) {
							enc.Encode(map[string]any{"found": false})
							return
						}
						status := account.CallSuccess
						if tc.mode == "failed" {
							status = account.CallOutOfGas
						}
						gas, slot, origin := 9, b.Header.Height+act, 1
						switch tc.mode {
						case "badOrigin":
							origin++
						case "badStatus":
							status = "bogus"
						case "shortGas":
							status = account.CallOutOfGas
							gas--
						}
						if tc.mode == "badGas" {
							gas++
						}
						if tc.mode == "badSlot" {
							slot++
						}
						at := r.URL.Query().Get("at")
						mid := hex.EncodeToString(wantID[:])
						if origin != 1 {
							mid = "wrong"
						}
						if slot != b.Header.Height+act {
							at = "wrong"
						}
						enc.Encode(map[string]any{"id": mid, "at": at, "found": true, "status": status, "gasUsed": gas, "tx": tx, "dst": 2, "seq": want.Seq, "contract": string(account.ContractID([32]byte{5})), "origin": origin, "slot": slot})
					case strings.Contains(r.URL.Path, "/heights/"):
						v := neighbor.Candidate{Height: b.Header.Height, Head: head.ID(), HeadHeight: head.Header.Height, IDs: []core.ID{b.ID()}}
						if id == 2 && (tc.mode == "pending" || behind) {
							v.IDs = nil
							v.HeadHeight = b.Header.Height - 1
						}
						writePeer(w, v)
					default:
						env := b
						if strings.HasSuffix(r.URL.Path, fmt.Sprintf("%x", head.ID())) {
							env = head
						}
						raw, _ := composed.EncodeNeighbor(env)
						writePeer(w, peerBlock{id, fmt.Sprintf("%x", env.ID()), raw})
					}
				}))
				t.Cleanup(server.Close)
				return server.URL
			}
			peers := []string{node(2, dst, false)}
			if tc.mode == "lagging" {
				peers = append([]string{node(2, dst, true)}, peers...)
			}
			g, err := NewGateway(mf, [][]string{{node(1, src, false)}, peers}, http.DefaultClient)
			if err != nil {
				t.Fatal(err)
			}
			gw := httptest.NewServer(g.Handler())
			defer gw.Close()
			if status, _, _ := call(t, "GET", gw.URL+"/v1/messages/1/"+tx+"/x", nil); status != 400 {
				t.Fatalf("bad seq: %d", status)
			}
			status, out, _ := call(t, "GET", gw.URL+"/v1/messages/1/"+tx+"/"+tc.seq, nil)
			if status != 200 || out["status"] != tc.status || out["final"] != tc.final || out["tx"] != tx {
				t.Fatalf("%d %#v", status, out)
			}
			if tc.mode == "derived" {
				status, out, _ = call(t, "GET", gw.URL+"/v1/messages/"+hex.EncodeToString(wantID[:])+"?shard=1", nil)
				if status != 200 || out["parentMessage"] != tx || out["status"] != "success" {
					t.Fatalf("derived lookup %d %#v", status, out)
				}
			}
			if tc.status == "success" || tc.status == "failed" {
				if out["id"] != hex.EncodeToString(wantID[:]) || out["contract"] != string(account.ContractID([32]byte{5})) || out["dst"] != float64(2) {
					t.Fatalf("identity %#v", out)
				}
				hop := out["hops"].([]any)[1].(map[string]any)
				if hop["slot"] != fmt.Sprint(3+mf.Delay()) || hop["height"] != fmt.Sprint(3+mf.Delay()-act) {
					t.Fatalf("destination hop %#v", hop)
				}
			}
		})
	}
}
