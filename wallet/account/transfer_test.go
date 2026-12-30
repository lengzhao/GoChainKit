package accountwallet_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/asset"
	client "github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/model/account"
	gck "github.com/lengzhao/GoChainKit/wallet/account"
	"github.com/lengzhao/GoChainKit/wallet/account/gateway"
)

func TestTransferTracking(t *testing.T) {
	n, a, signer := setup(t)
	s, err := gck.Sign(t.Context(), n.p, a, gck.Tx{Kind: gck.KindXTransfer, Shard: account.ShardID(2), DstShard: account.ShardID(1), Nonce: 1, To: bob(), Amount: 50, Fee: 3}, signer)
	if err != nil {
		t.Fatal(err)
	}
	s.Amount = 999 // never trust a presentation field
	for _, tc := range []string{"reorg", "final", "slot", "amount", "destination", "response ID", "unknown", "unsupported", "signed ID", "shard", "invalid path", "nonadjacent"} {
		t.Run(tc, func(t *testing.T) {
			var polls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/transfers/2/"+s.ID {
					t.Errorf("path %s", r.URL.Path)
				}
				v := client.TransferStatus{Origin: 2, Tx: s.ID, Dst: 1, Amount: asset.Units(50), Status: client.TransferCredited, Final: true, Hops: []client.TransferHop{
					{Shard: 2, Slot: 10, ActualSlot: 10, Found: true, Verified: true, Final: true, Block: "A", Role: "sent"},
					{Shard: 1, Slot: 20, ActualSlot: 20, Found: true, Verified: true, Final: true, Block: "B", Role: "credited"},
				}}
				switch tc {
				case "reorg":
					if polls.Add(1) == 1 {
						v.Final = false
						v.Hops[1].Final = false
					} else {
						v.Hops[1].Block = "C"
					}
				case "slot":
					v.Hops[1].ActualSlot++
				case "amount":
					v.Amount = asset.Units(999)
				case "destination":
					v.Dst = 4
					v.Hops[1].Shard = 4
				case "response ID":
					v.Tx = strings.Repeat("0", 64)
				case "unsupported":
					http.NotFound(w, r)
					return
				case "unknown":
					v = client.TransferStatus{Origin: 2, Tx: s.ID, Status: client.TransferUnknown}
				case "nonadjacent":
					v.Dst = 3
					v.Hops[1].Shard = 3
				case "signed ID", "shard", "invalid path":
					t.Error("unexpected request")
				}
				for i := range v.Hops {
					h := &v.Hops[i]
					h.Block = fmt.Sprintf("%064x", h.Block)
					h.Height = h.Slot
					if h.Final {
						h.Finality = &client.Finality{Shard: h.Shard, Height: h.Height, Block: h.Block, CheckpointHeight: h.Height, Checkpoint: h.Block, Final: true}
					}
				}
				json.NewEncoder(w).Encode(v)
			}))
			defer srv.Close()
			gw := gateway.Gateway{Base: srv.URL, HTTP: srv.Client()}
			in := s
			switch tc {
			case "signed ID":
				in.ID = strings.Repeat("0", 64)
			case "shard":
				in.Shard = 1
			case "invalid path":
				if _, err := gw.Transfer(t.Context(), 2, "../"); err == nil {
					t.Fatal("accepted path")
				}
				return
			case "reorg":
				tr, err := gw.Track(t.Context(), 2, s.ID, "final", 5*time.Second)
				if err != nil || !tr.Reached || len(tr.History) != 2 || tr.History[0].Stage != "arrived" || !tr.History[1].ArrivalRevoked || !tr.History[1].Recredited {
					t.Fatalf("missing reorg history: %+v %v", tr, err)
				}
				return
			case "nonadjacent", "final":
				tr, err := gw.Track(t.Context(), 2, s.ID, "final", 500*time.Millisecond)
				if err != nil || len(tr.History) != 1 || tr.Reached != (tc == "final") {
					t.Fatalf("track %+v %v", tr, err)
				}
				if tc == "nonadjacent" {
					return
				}
			}
			v, err := gw.TransferOf(t.Context(), n.p, in)
			switch tc {
			case "final":
				if err != nil || v.Stage() != "final" {
					t.Fatalf("final: %+v %v", v, err)
				}
			case "slot":
				if err != nil || v.Stage() != "incomplete" || v.Final || v.Hops[1].Verified {
					t.Fatalf("slot: %+v %v", v, err)
				}
			case "unknown":
				if err != nil || v.Stage() != "unknown" {
					t.Fatalf("unknown: %+v %v", v, err)
				}
			case "unsupported":
				if !errors.Is(err, gateway.ErrNoTransferQuery) {
					t.Fatal(err)
				}
			default:
				if err == nil {
					t.Fatalf("accepted %+v", v)
				}
			}
		})
	}
}

func TestResolveBindsChainAndWire(t *testing.T) {
	n, a, signer := setup(t)
	tx := transfer(1, 1, 2)
	s, err := gck.Sign(t.Context(), n.p, a, tx, signer)
	if err != nil {
		t.Fatal(err)
	}
	s.Amount = 999
	s.ID = strings.ToUpper(s.ID)
	got, err := s.Resolve(n.p)
	if err != nil || got.Amount != tx.Amount || got.Kind != tx.Kind {
		t.Fatal(got, err)
	}
	other := *n.p
	other.Shards = append([]gck.Shard(nil), n.p.Shards...)
	other.Shards[0].Chain = strings.Repeat("af", 32)
	for _, p := range []*gck.Platform{nil, &other} {
		if _, err := s.Resolve(p); err == nil {
			t.Fatal("accepted wrong platform")
		}
	}
	for _, change := range []func(*gck.Signed){
		func(s *gck.Signed) { s.Shard = 0 }, func(s *gck.Signed) { s.Shard = 2 }, func(s *gck.Signed) { s.ID = "" }, func(s *gck.Signed) { s.Data = "!" }} {
		altered := s
		change(&altered)
		if _, err := altered.Resolve(n.p); err == nil {
			t.Fatal("accepted inconsistent submission")
		}
	}
}
