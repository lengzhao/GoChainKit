package main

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
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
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
				m := sc.Envelope{Version: sc.EnvelopeVersion, Kind: sc.KindCall, Origin: 1, NextHop: 2, Dst: 2, Seq: seq, Platform: mf.PlatformID(), Payload: sc.Call{Contract: [32]byte{5}, Gas: 9, Input: []byte("{}")}.Encode()}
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
			receipt, _ := json.Marshal(account.Receipt{Status: rs, Messages: msgs})
			block := func(height uint64) composed.Envelope {
				return composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Height: height, Links: make([]*composed.Link, sc.Directions)}}
			}
			src := block(3)
			src.Header.Links[sc.Left] = &composed.Link{Out: sc.OutRoot(mf.PlatformID(), 1, 3, 2, envs)}
			if tc.mode == "badRoot" {
				src.Header.Links[sc.Left].Out[0] ^= 1
			}
			dst := block(3 + mf.Delay() - act)
			dst.Header.Links[sc.Parent] = &composed.Link{Ref: []byte(src.ID())}
			if tc.mode == "fork" {
				dst.Header.Links[sc.Parent].Ref[0] ^= 1
			}
			want, _ := sc.DecodeEnvelope(msgs[0])
			if tc.seq == "1" {
				want, _ = sc.DecodeEnvelope(msgs[1])
			}
			wantID := want.ID()
			node := func(id uint64, b composed.Envelope, behind bool) string {
				head := block(b.Header.Height + 1)
				head.Header.Parent = []byte(b.ID())
				if tc.mode == "final" || id == 1 {
					head.Header.Finality, _ = json.Marshal(poa.Finality{Finalized: poa.Checkpoint{Height: b.Header.Height, ID: []byte(b.ID())}})
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					enc := json.NewEncoder(w)
					switch {
					case id == 2 && tc.mode == "offline":
						w.WriteHeader(503)
					case r.URL.Path == "/v1/receipts/"+tx:
						if tc.mode == "unknown" {
							w.WriteHeader(404)
							return
						}
						enc.Encode(map[string]any{"id": tx, "blockId": fmt.Sprintf("%x", src.ID()), "data": receipt})
					case strings.Contains(r.URL.Path, "/outbox/"):
						enc.Encode(neighbor.Page{Block: src.ID(), NextHop: 2, Pages: 1, Count: uint32(len(msgs)), Items: msgs})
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
						enc.Encode(map[string]any{"found": true, "status": status, "gasUsed": gas, "origin": origin, "slot": slot})
					case strings.Contains(r.URL.Path, "/heights/"):
						v := neighbor.Candidate{Height: b.Header.Height, Head: head.ID(), HeadHeight: head.Header.Height, IDs: []core.ID{b.ID()}}
						if id == 2 && (tc.mode == "pending" || behind) {
							v.IDs = nil
							v.HeadHeight = b.Header.Height - 1
						}
						enc.Encode(v)
					default:
						env := b
						if strings.HasSuffix(r.URL.Path, fmt.Sprintf("%x", head.ID())) {
							env = head
						}
						raw, _ := composed.EncodeNeighbor(env)
						enc.Encode(map[string]any{"shard": id, "hash": fmt.Sprintf("%x", env.ID()), "raw": raw})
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
