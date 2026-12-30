package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/model/account"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
)

func TestManagedNonceAndReplay(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t, 1)
	dir, _ := keystoreWith(t, "alice")
	w := openTestWallet(t, dir, "alice")
	q := queuePath(t.TempDir(), f.platform.ChainID(1), 1, w.Addr)
	build := func(n uint64, prior *account.Transaction) (query.Signed, error) {
		fee := asset.Units(1)
		if prior != nil {
			fee = asset.Units(2)
		}
		return w.Sign(ctx, f.platform, 1, w.Transfer(asset.Address{9}, asset.Units(10), fee, n, nil))
	}
	type result struct {
		s   query.Signed
		err error
	}
	results := make(chan result, 3)
	for range 3 {
		go func() {
			var r result
			r.err = q.withStore(ctx, func(o wallet.Outbox) error {
				var e error
				r.s, e = o.Prepare(ctx, 0, 0, false, build)
				return e
			})
			results <- r
		}()
	}
	seen := map[uint64]query.Signed{}
	for range 3 {
		r := <-results
		if r.err != nil || r.s.Nonce < 1 || r.s.Nonce > 3 || seen[r.s.Nonce].ID != "" {
			t.Fatal(r)
		}
		seen[r.s.Nonce] = r.s
	}
	var next query.Signed
	if err := q.withStore(ctx, func(o wallet.Outbox) error {
		rows, err := o.Pending(ctx, 0)
		if err != nil || len(rows) != 3 || rows[0].Signed.ID != seen[1].ID {
			t.Fatal(rows, err)
		}
		if _, e := o.Prepare(ctx, 0, 1, false, build); e == nil {
			t.Fatal("reused nonce")
		}
		next, err = o.Prepare(ctx, 0, 1, true, build)
		if err != nil {
			return err
		}
		if ok, e := o.Claim(ctx, rows[0], time.Now().Add(time.Hour)); ok || e != nil {
			t.Fatal("old snapshot claimed", e)
		}
		if err = o.Pause(ctx, seen[1]); err != nil {
			return err
		}
		return o.Pause(ctx, seen[3])
	}); err != nil {
		t.Fatal(err)
	}
	stub := &gatewayStub{f: f, status: "accepted", confirmed: map[string]bool{seen[2].ID: true}}
	unavailable := true
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if unavailable && r.URL.Path == "/v1/transactions/"+next.ID {
			rw.WriteHeader(503)
			return
		}
		stub.ServeHTTP(rw, r)
	}))
	defer srv.Close()
	g := &gateway.Gateway{BaseURL: srv.URL, HTTP: srv.Client()}
	var out bytes.Buffer
	if e := runAccount([]string{"pending", "--api", srv.URL, "--address", hex.EncodeToString(w.Addr[:]), "--shard", "1", "--keystore", filepath.Join(t.TempDir(), "absent"), "--outbox", filepath.Dir(q.path)}, &out, nil); e != nil || !bytes.Contains(out.Bytes(), []byte(next.ID)) {
		t.Fatal("keyless pending", e, out.String())
	}
	now := time.Now().Add(time.Minute)
	pass := func() error {
		return q.pass(ctx, g, true, func(any) error { return nil }, func() time.Time { return now })
	}
	if pass() == nil || len(stub.submitted) != 0 {
		t.Fatal("replayed during lookup outage")
	}
	unavailable = false
	if err := pass(); err != nil || len(stub.submitted) != 1 || !bytes.Equal(stub.submitted[0], decodeSigned(t, next)) {
		t.Fatal("expected exact replacement", err)
	}
	delete(stub.confirmed, next.ID)
	if err := pass(); err != nil || len(stub.submitted) != 1 {
		t.Fatal("ignored backoff", err)
	}
	if err := q.withStore(ctx, func(o wallet.Outbox) error {
		for i := 1; i < wallet.MaxReplays; i++ {
			rows, e := o.Pending(ctx, 0)
			if e != nil {
				return e
			}
			if ok, e := o.Claim(ctx, rows[0], rows[0].Next); !ok || e != nil {
				t.Fatal("claim", i, e)
			}
		}
		rows, e := o.Pending(ctx, 0)
		if e != nil {
			return e
		}
		if ok, e := o.Claim(ctx, rows[0], rows[0].Next); ok || e != nil {
			t.Fatal("exceeded replay limit", e)
		}
		if rows, e = o.Pending(ctx, 3); e != nil || len(rows) != 0 {
			t.Fatal("not pruned", rows, e)
		}
		if _, e = o.Pending(ctx, 2); !errors.Is(e, wallet.ErrStaleNonce) {
			t.Fatal("accepted stale nonce", e)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
