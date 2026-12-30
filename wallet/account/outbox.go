package accountwallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	sign "github.com/lengzhao/GoChainKit/cap/signer"
	db "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	suite "github.com/lengzhao/WalletKit/keystore/ed25519"
)

// Outbox serializes signed nonce reservations through a transactional store.
// All callers for a signing account must share the same database.
type Outbox struct {
	Store  db.Database
	Chain  core.ID
	Shard  uint64
	Sender asset.Address
}

type Pending struct {
	Paused   bool
	Signed   query.Signed
	Attempts uint
	Next     time.Time
}

const MaxReplays = 5
const nonceWindow = 64

var ErrStaleNonce = errors.New("account nonce moved backwards")

func (p Pending) NextReplay(now time.Time) time.Time {
	return now.UTC().Add((5 * time.Second) << (p.Attempts + 1))
}

func (o Outbox) namespace() string {
	return fmt.Sprintf("wallet/v1/%x/%d/%x", o.Chain, o.Shard, o.Sender[:])
}
func nonceKey(n uint64) []byte { return []byte(fmt.Sprintf("tx/%020d", n)) }

func (o Outbox) Validate(ctx context.Context, s query.Signed) (account.Transaction, error) {
	t, err := DecodeSigned(s)
	if err != nil {
		return t, err
	}
	if s.Shard != o.Shard || t.Sender() != o.Sender || t.Nonce != s.Nonce || s.Fee != t.MaxFee {
		return t, errors.New("outbox identity mismatch")
	}
	expected, err := EncodeSigned(t, o.Chain)
	if err != nil {
		return t, err
	}
	if expected.ID != s.ID || expected.Data != s.Data {
		return t, errors.New("outbox transaction mismatch")
	}
	payload, err := t.SigningPayload()
	if err != nil {
		return t, err
	}
	return t, (suite.Verifier[core.ID]{}).Verify(ctx, sign.PublicKey{Algorithm: account.KeyAlgorithm, Bytes: t.PublicKey}, account.Domain(o.Chain), payload, t.Signature)
}

func putPending(w db.Writer, ns string, p Pending) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return w.Put(ns, nonceKey(p.Signed.Nonce), data)
}

// update rejects stale account reads and releases only consumed nonces.
func (o Outbox) update(ctx context.Context, confirmed uint64, fn func(db.Writer, map[uint64]Pending) error) error {
	if o.Store == nil || o.Chain == "" || o.Shard == 0 {
		return errors.New("outbox needs storage and signing chain")
	}
	ns := o.namespace()
	return o.Store.Update(ctx, func(w db.Writer) error {
		exists, err := w.HasNamespace(ns)
		if err != nil {
			return err
		}
		if !exists {
			if err = w.CreateNamespace(ns); err != nil {
				return err
			}
		} else {
			b, e := w.Get(ns, []byte("confirmed"))
			if e != nil {
				return e
			}
			var last uint64
			if e = json.Unmarshal(b, &last); e != nil {
				return e
			}
			if confirmed < last {
				return fmt.Errorf("%w: %d below %d", ErrStaleNonce, confirmed, last)
			}
		}
		data, _ := json.Marshal(confirmed)
		if err = w.Put(ns, []byte("confirmed"), data); err != nil {
			return err
		}
		rows := map[uint64]Pending{}
		var consumed [][]byte
		err = w.Scan(ns, []byte("tx/"), func(k, v []byte) error {
			var row Pending
			if e := json.Unmarshal(v, &row); e != nil {
				return e
			}
			n := row.Signed.Nonce
			if n == 0 || string(k) != string(nonceKey(n)) {
				return errors.New("invalid outbox nonce")
			}
			if n <= confirmed {
				consumed = append(consumed, k)
			} else {
				rows[n] = row
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, k := range consumed {
			if err = w.Delete(ns, k); err != nil {
				return err
			}
		}
		return fn(w, rows)
	})
}

// Prepare commits the exact signed bytes before any network send. The builder
// runs inside the write transaction and must not access this store or broadcast.
func (o Outbox) Prepare(ctx context.Context, confirmed, requested uint64, bump bool, build func(uint64, *account.Transaction) (query.Signed, error)) (query.Signed, error) {
	var result query.Signed
	err := o.update(ctx, confirmed, func(w db.Writer, rows map[uint64]Pending) error {
		n := requested
		if n == 0 && !bump {
			for n = confirmed + 1; n != 0; n++ {
				if _, used := rows[n]; !used {
					break
				}
			}
		}
		if n <= confirmed || n-confirmed > nonceWindow {
			return errors.New("nonce consumed, exhausted or outside wallet window")
		}
		old, used := rows[n]
		if bump != used {
			return errors.New("bump requires a pending nonce, new submissions require an unused nonce")
		}
		var prior *account.Transaction
		if bump {
			t, e := o.Validate(ctx, old.Signed)
			if e != nil {
				return e
			}
			prior = &t
		}
		signed, e := build(n, prior)
		if e != nil {
			return e
		}
		t, e := o.Validate(ctx, signed)
		if e != nil {
			return e
		}
		if t.Nonce != n {
			return errors.New("builder changed reserved nonce")
		}
		if bump {
			previous, e := DecodeSigned(old.Signed)
			if e != nil {
				return e
			}
			if !account.FeeBump(previous.MaxFee, t.MaxFee) {
				return errors.New("raise fee cap by at least 10%")
			}
			previous.MaxFee = t.MaxFee
			previous.Signature = t.Signature
			expected, e := EncodeSigned(previous, o.Chain)
			if e != nil || expected.ID != signed.ID {
				return errors.New("replacement changed transaction intent")
			}
		}
		result = signed
		return putPending(w, o.namespace(), Pending{Signed: signed, Next: time.Now().UTC().Add(5 * time.Second)})
	})
	if err != nil {
		return query.Signed{}, err
	}
	return result, nil
}

// Pending returns a nonce-ordered snapshot. Recheck the ID with Claim before sending.
func (o Outbox) Pending(ctx context.Context, confirmed uint64) ([]Pending, error) {
	var list []Pending
	err := o.update(ctx, confirmed, func(_ db.Writer, rows map[uint64]Pending) error {
		for i := uint64(1); i <= nonceWindow && confirmed+i != 0; i++ {
			if p, ok := rows[confirmed+i]; ok {
				if _, err := o.Validate(ctx, p.Signed); err != nil {
					return err
				}
				list = append(list, p)
			}
		}
		return nil
	})
	return list, err
}

// Claim atomically budgets one replay and fences stale snapshots after a bump.
func (o Outbox) Claim(ctx context.Context, p Pending, now time.Time) (bool, error) {
	claimed := false
	ns := o.namespace()
	err := o.Store.Update(ctx, func(w db.Writer) error {
		b, e := w.Get(ns, nonceKey(p.Signed.Nonce))
		if errors.Is(e, db.ErrNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		var row Pending
		if e = json.Unmarshal(b, &row); e != nil {
			return e
		}
		if row.Paused || row.Signed.ID != p.Signed.ID || row.Signed.Data != p.Signed.Data || row.Attempts != p.Attempts || row.Attempts >= MaxReplays || now.Before(row.Next) {
			return nil
		}
		row.Next = row.NextReplay(now)
		row.Attempts++
		claimed = true
		return putPending(w, ns, row)
	})
	return claimed && err == nil, err
}

// Pause stops automatic replay after a definitive rejection. An old response
// must never disable a newer replacement.
func (o Outbox) Pause(ctx context.Context, s query.Signed) error {
	ns := o.namespace()
	return o.Store.Update(ctx, func(w db.Writer) error {
		b, e := w.Get(ns, nonceKey(s.Nonce))
		if errors.Is(e, db.ErrNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		var p Pending
		if e = json.Unmarshal(b, &p); e != nil {
			return e
		}
		if p.Signed.ID != s.ID {
			return nil
		}
		p.Paused = true
		return putPending(w, ns, p)
	})
}
