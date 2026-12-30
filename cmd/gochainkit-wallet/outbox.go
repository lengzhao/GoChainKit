package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/client/httpapi"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/backend"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	bolt "go.etcd.io/bbolt"
)

type queue struct {
	path  string
	scope wallet.Outbox
}

func queuePath(dir string, chain core.ID, shard uint64, sender asset.Address) queue {
	return queue{filepath.Join(dir, fmt.Sprintf("%x-%d-%x.db", chain, shard, sender[:])), wallet.Outbox{Chain: chain, Shard: shard, Sender: sender}}
}

// The file lock is also the cross-process signing lock. Never hold it during
// gateway requests, receipt waits, or the interval between replay passes.
func (q queue) withStore(ctx context.Context, fn func(wallet.Outbox) error) error {
	b, err := backend.NewBolt(backend.BoltConfig{Path: q.path})
	if err != nil {
		return err
	}
	for {
		store, e := b.Open(ctx)
		if errors.Is(e, bolt.ErrTimeout) {
			continue
		}
		if e != nil {
			return e
		}
		q.scope.Store = store
		return errors.Join(fn(q.scope), store.Close())
	}
}

type queueStatus struct {
	Nonce    uint64       `json:"nonce"`
	ID       string       `json:"id"`
	Fee      asset.Amount `json:"fee"`
	Attempts uint         `json:"attempts"`
	Next     time.Time    `json:"next"`
	State    string       `json:"state"`
}

func (q queue) run(ctx context.Context, g *gateway.Gateway, replay, watch bool, print func(any) error) error {
	for {
		err := q.pass(ctx, g, replay, print, time.Now)
		var api *httpapi.APIError
		retry := httpapi.Ambiguous(err) || errors.Is(err, wallet.ErrStaleNonce) || (errors.As(err, &api) && api.Status == 429)
		if !watch || err != nil && !retry {
			return err
		}
		if err != nil {
			if e := print(map[string]string{"error": err.Error()}); e != nil {
				return e
			}
		}
		select {
		case <-ctx.Done():
			if err == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil
			}
			return errors.Join(ctx.Err(), err)
		case <-time.After(5 * time.Second):
		}
	}
}

func (q queue) pass(ctx context.Context, g *gateway.Gateway, replay bool, print func(any) error, clock func() time.Time) error {
	st, err := g.Account(ctx, q.scope.Shard, q.scope.Sender)
	if err != nil {
		return err
	}
	var rows []wallet.Pending
	err = q.withStore(ctx, func(o wallet.Outbox) error {
		var e error
		rows, e = o.Pending(ctx, st.Nonce)
		return e
	})
	if err != nil {
		return err
	}
	statuses := make([]queueStatus, 0, len(rows))
	for _, row := range rows {
		s := row.Signed
		result := queueStatus{s.Nonce, s.ID, s.Fee, row.Attempts, row.Next, "queued"}
		statuses = append(statuses, result)
		current := &statuses[len(statuses)-1]
		if row.Paused {
			current.State = "paused"
			continue
		}
		if row.Attempts >= wallet.MaxReplays {
			current.State = "exhausted"
			continue
		}
		if !replay {
			continue
		}
		if clock().Before(row.Next) {
			current.State = "backoff"
			continue
		}
		tx, e := g.Transaction(ctx, s.ID, s.Shard)
		if e == nil {
			if tx.Status != "pending" && tx.Status != "confirmed" {
				return fmt.Errorf("unexpected status for %s", s.ID)
			}
			current.State = tx.Status
			continue
		}
		var api *httpapi.APIError
		if !errors.As(e, &api) || api.Status != 404 || api.Code != "not_found" {
			return e
		}
		var claimed bool
		now := clock()
		if e = q.withStore(ctx, func(o wallet.Outbox) error {
			var claimErr error
			claimed, claimErr = o.Claim(ctx, row, now)
			return claimErr
		}); e != nil {
			return e
		}
		if !claimed {
			current.State = "changed"
			continue
		}
		current.Attempts++
		current.Next = row.NextReplay(now)
		a, e := q.send(ctx, g, s)
		if e != nil && !errors.Is(e, gateway.ErrDuplicate) {
			var paused *pausedError
			if errors.As(e, &paused) {
				current.State = "paused"
				continue
			}
			return fmt.Errorf("replay %s: %w", s.ID, e)
		}
		current.State = a.Status
	}
	return print(statuses)
}

type pausedError struct{ error }

func (e *pausedError) Unwrap() error { return e.error }

func (q *queue) send(ctx context.Context, g *gateway.Gateway, s query.Signed) (gateway.Admission, error) {
	a, err := g.SubmitWithLookup(ctx, s)
	var api *httpapi.APIError
	if q != nil && !errors.Is(err, httpapi.ErrSubmissionUnknown) && errors.As(err, &api) && api.Status >= 400 && api.Status < 500 && api.Status != 408 && api.Status != 429 {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if e := q.withStore(cleanup, func(o wallet.Outbox) error { return o.Pause(cleanup, s) }); e != nil {
			return a, errors.Join(err, e)
		}
		return a, &pausedError{err}
	}
	return a, err
}
