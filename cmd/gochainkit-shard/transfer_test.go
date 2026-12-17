package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	sc "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

func TestAdjacentTransferQuery(t *testing.T) {
	mf, _, _, _ := gatewayFixture(t)
	tx := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		mode, status string
		final        bool
	}{
		{"lagging", "credited", false}, {"unknown", "unknown", false}, {"pending", "in_flight", false}, {"fork", "incomplete", false}, {"badTx", "incomplete", false}, {"offline", "incomplete", false}, {"arrived", "credited", false}, {"final", "credited", true},
		{"badHead", "incomplete", false}, {"badCheckpointParent", "incomplete", false},
		{"badParent", "incomplete", false}, {"badFinal", "incomplete", false}, {"notCarried", "incomplete", false}, {"listOffline", "incomplete", false}, {"badList", "incomplete", false}, {"dstListOffline", "credited", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			m := sc.Envelope{Version: sc.EnvelopeVersion, Kind: sc.KindTransfer, Origin: 1, NextHop: 2, Dst: 2, Platform: mf.PlatformID(), Payload: sc.Transfer{Amount: assetcap.Units(42)}.Encode()}
			for i := range m.OriginTx {
				m.OriginTx[i] = 0xab
			}
			if tc.mode == "badTx" {
				m.OriginTx[0] = 0
			}
			block := func(height uint64) composed.Envelope {
				return composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Height: height, Links: make([]*composed.Link, sc.Directions)}}
			}
			src := block(3)
			list := []sc.Envelope{m}
			if tc.mode == "notCarried" {
				other := m
				other.OriginTx[1] ^= 1
				list = []sc.Envelope{other}
			}
			src.Header.Links[sc.Left] = &composed.Link{Out: sc.OutRoot(m.Platform, 1, 3, 2, list)}
			dst := block(3 + mf.Delay())
			dst.Header.Links[sc.Parent] = &composed.Link{Ref: []byte(src.ID())}
			if tc.mode == "fork" {
				dst.Header.Links[sc.Parent].Ref[0] ^= 1
			}
			node := func(id uint64, b composed.Envelope, behind bool) string {
				head := block(b.Header.Height + 1)
				head.Header.Parent = []byte(b.ID())
				if tc.mode == "final" || id == 1 {
					head.Header.Finality, _ = json.Marshal(poa.Finality{Finalized: poa.Checkpoint{Height: b.Header.Height, ID: []byte(b.ID())}})
				}
				if id == 2 {
					switch tc.mode {
					case "badHead":
						head.Header.Height = b.Header.Height
					case "badCheckpointParent":
						head.Header.Height++
						head.Header.Finality, _ = json.Marshal(poa.Finality{Finalized: poa.Checkpoint{Height: b.Header.Height + 1, ID: make([]byte, 32)}})
					case "badParent":
						head.Header.Parent[0] ^= 1
					case "badFinal":
						head.Header.Finality, _ = json.Marshal(poa.Finality{Finalized: poa.Checkpoint{Height: b.Header.Height, ID: make([]byte, 32)}})
					}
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
						enc.Encode(map[string]any{"id": tx, "blockId": fmt.Sprintf("%x", src.ID()), "data": append([]byte{6}, m.Encode()...)})
					case strings.Contains(r.URL.Path, "/outbox/"):
						if tc.mode == "listOffline" || tc.mode == "dstListOffline" && id == 2 {
							w.WriteHeader(503)
							return
						}
						items := [][]byte{}
						for _, x := range list {
							items = append(items, x.Encode())
						}
						if tc.mode == "badList" {
							items = append(items, items[0])
						}
						enc.Encode(neighbor.Page{Block: src.ID(), NextHop: 2, Pages: 1, Count: uint32(len(items)), Items: items})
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
			status, out, _ := call(t, "GET", gw.URL+"/v1/transfers/1/"+tx, nil)
			if status != 200 || out["status"] != tc.status || out["final"] != tc.final || out["tx"] != tx {
				t.Fatalf("%d %#v", status, out)
			}
			if tc.status == "credited" && out["amount"] != "42" {
				t.Fatal(out)
			}
			// Evidence failures: a list contradicting the receipt is a
			// conflict; an unreadable or unverifiable list is a read error,
			// which wallets never take as a revocation.
			hops, _ := out["hops"].([]any)
			var dstHop map[string]any
			if len(hops) == 2 {
				dstHop, _ = hops[1].(map[string]any)
			}
			switch tc.mode {
			case "notCarried":
				if dstHop == nil || dstHop["conflict"] == nil || dstHop["verified"] != false {
					t.Fatal(out)
				}
			case "listOffline", "badList":
				if dstHop == nil || dstHop["error"] == nil || dstHop["conflict"] != nil || dstHop["verified"] != false {
					t.Fatal(out)
				}
			}
		})
	}
}

func TestOutboxPageLimits(t *testing.T) {
	id := core.ID(strings.Repeat("a", 32))
	m := sc.Envelope{Version: sc.EnvelopeVersion, Kind: sc.KindTransfer, Origin: 1, NextHop: 2, Dst: 2, Payload: sc.Transfer{Amount: assetcap.Units(1)}.Encode()}
	for _, mode := range []string{"valid", "count", "pages", "limit", "empty", "overflow"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := neighbor.Page{Block: id, NextHop: 2, Pages: 2, Count: 2, Items: [][]byte{m.Encode()}}
				if r.URL.Query().Get("page") == "1" {
					p.Index = 1
					switch mode {
					case "count":
						p.Count = 3
					case "pages":
						p.Pages = 1
					case "overflow":
						p.Items = append(p.Items, m.Encode())
					}
				} else if mode == "empty" {
					p.Items = nil
				} else if mode == "limit" {
					p.Count = 3
				}
				_ = json.NewEncoder(w).Encode(p)
			}))
			defer srv.Close()
			c, e := neighbor.NewClient(srv.URL, srv.Client())
			if e != nil {
				t.Fatal(e)
			}
			got, e := outbox(t.Context(), c, 1, id, 2, 2)
			if mode == "valid" {
				if e != nil || len(got) != 2 {
					t.Fatal(len(got), e)
				}
			} else if e == nil {
				t.Fatal("invalid page accepted")
			}
		})
	}
}
