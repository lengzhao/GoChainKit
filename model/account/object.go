package account

import (
	"context"
	"encoding/binary"
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lengzhao/GoChainKit/cap/asset"
	cc "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	common "github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/system"
)

// Durations are in seconds. Consensus uses whole blocks, never local time.
const (
	leaseDay          uint64 = 86400
	defaultSeconds           = 365 * leaseDay
	maxSeconds               = 5 * 365 * leaseDay
	maxExpiring              = 64
	maxExpiringFields        = 512
	maxExpiringBytes         = 2 << 20
)

type leasedObject struct {
	Owner   string
	Balance asset.Amount
	Expiry  uint64
	Fields  map[string]int
}

func objectKey(a asset.Address, id string) string {
	return "model/account/object/" + string(a[:]) + string(byte(len(id))) + id
}
func expiryKey(height uint64) string {
	return "model/account/expiry/" + string(binary.BigEndian.AppendUint64(nil, height))
}
func readObject(ctx context.Context, st store, key string) (*leasedObject, error) {
	data, ok, err := st.Get(ctx, key)
	if err != nil || !ok {
		return nil, err
	}
	var obj leasedObject
	if err = wirecodec.Unmarshal(data, &obj); err != nil {
		return nil, err
	}
	return &obj, nil
}
func putLease(ctx context.Context, st store, key string, v any) error {
	b, err := wirecodec.Marshal(v)
	if err != nil {
		return err
	}
	return st.Set(ctx, key, b)
}
func (o *leasedObject) sizes() (names, values int) {
	for k, n := range o.Fields {
		names += len(k)
		values += n
	}
	return
}
func (o *leasedObject) weight() int {
	k, v := o.sizes()
	return 256 + k + v + 64*len(o.Fields)
}
func (g GasSchedule) rent(size int, blocks uint64) uint64 {
	const unit = 1024 * leaseDay
	return (uint64(size)*blocks*g.ObjectBlockSeconds*g.ObjectGasPerKiBDay + unit - 1) / unit
}

type expiryCost struct{ Bytes, Fields int }
type expiryBucket map[string]expiryCost

func bucket(ctx context.Context, st store, height uint64) (expiryBucket, error) {
	b, ok, err := st.Get(ctx, expiryKey(height))
	if err != nil || !ok {
		return nil, err
	}
	var x expiryBucket
	err = wirecodec.Unmarshal(b, &x)
	return x, err
}

// Reserve cleanup work when writing, so no expired object can remain pending.
func schedule(ctx context.Context, st store, key string, height uint64, o *leasedObject) error {
	x, err := bucket(ctx, st, height)
	if err != nil {
		return err
	}
	if o == nil {
		if _, ok := x[key]; !ok {
			return errors.New("missing object expiry entry")
		}
		delete(x, key)
		if len(x) == 0 {
			return st.Delete(ctx, expiryKey(height))
		}
	} else {
		if x == nil {
			x = make(expiryBucket)
		}
		x[key] = expiryCost{o.weight(), len(o.Fields)}
		var bytes, fields int
		for _, v := range x {
			bytes += v.Bytes
			fields += v.Fields
		}
		if len(x) > maxExpiring || bytes > maxExpiringBytes || fields > maxExpiringFields {
			return cc.ErrRejected
		}
	}
	return putLease(ctx, st, expiryKey(height), x)
}
func ownerAddress(owner string) (asset.Address, error) {
	a, err := common.ParseAddress(strings.TrimPrefix(owner, "contract_"))
	if err != nil || system.Reserved(a) || owner != string(SenderID(a)) && owner != string(ContractID(a)) {
		return a, cc.ErrRejected
	}
	return a, nil
}
func removeObject(ctx context.Context, st store, key string, o *leasedObject) error {
	if !o.Balance.IsZero() {
		a, err := ownerAddress(o.Owner)
		if err != nil {
			return err
		}
		if err = system.CreditBalance(ctx, st, a, o.Balance); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(o.Fields))
	for k := range o.Fields {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if err := st.Delete(ctx, key+"/"+k); err != nil {
			return err
		}
	}
	return st.Delete(ctx, key)
}

func expireObjects(ctx context.Context, st store, height uint64) error {
	x, err := bucket(ctx, st, height)
	if err != nil || len(x) == 0 {
		return err
	}
	keys := make([]string, 0, len(x))
	for k := range x {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		o, err := readObject(ctx, st, k)
		if err != nil {
			return err
		}
		if o == nil || o.Expiry != height {
			return errors.New("inconsistent object expiry")
		}
		if err = removeObject(ctx, st, k, o); err != nil {
			return err
		}
	}
	return st.Delete(ctx, expiryKey(height))
}
func (h *host) ApplyObject(ctx context.Context, q cc.ObjectRequest) (r cc.ObjectResult, err error) {
	a, e := ContractAddress(q.Contract)
	env, ok := h.invocation.Env.(model.HeightContext)
	if e != nil || !ok || len(h.stack) == 0 || h.stack[len(h.stack)-1] != a || len(q.ID) == 0 || len(q.ID) > 128 || !utf8.ValidString(q.ID) || len(q.Key) > 1024 || !utf8.ValidString(q.Key) || len(q.Value) > 64<<10 {
		return r, cc.ErrRejected
	}
	now := env.Height()
	gas := h.contracts.gas
	defaultLease, maxLease := defaultSeconds/gas.ObjectBlockSeconds, maxSeconds/gas.ObjectBlockSeconds
	key := objectKey(a, q.ID)
	o, err := readObject(ctx, h.state, key)
	if err != nil {
		return r, err
	}
	live := o != nil && o.Expiry > now
	if q.Op == "exists" {
		r.Exists = live
		return r, nil
	}
	if q.Op == "create" {
		if live || now > ^uint64(0)-defaultLease {
			return r, cc.ErrRejected
		}
		if _, err = ownerAddress(string(q.Sender)); err != nil {
			return r, err
		}
		if o != nil {
			if err = schedule(ctx, h.state, key, o.Expiry, nil); err != nil {
				return r, err
			}
			if err = removeObject(ctx, h.state, key, o); err != nil {
				return r, err
			}
		}
		o = &leasedObject{Owner: string(q.Sender), Expiry: now + defaultLease, Fields: map[string]int{}}
		r.Owner = o.Owner
		r.Rent = gas.rent(o.weight(), defaultLease)
		if err = schedule(ctx, h.state, key, o.Expiry, o); err != nil {
			return r, err
		}
		return r, putLease(ctx, h.state, key, o)
	}
	if !live {
		return r, cc.ErrRejected
	}
	if q.Op == "owner" {
		r.Owner = o.Owner
		return r, nil
	}
	field := key + "/" + q.Key
	if q.Op == "get" {
		r.Value, r.Exists, err = h.state.Get(ctx, field)
		return r, err
	}
	switch q.Op {
	case "balance":
		r.Balance = o.Balance.String()
		return r, nil
	case "expiry":
		r.Expiry = o.Expiry
		return r, nil
	case "deposit":
		// The current contract pays from its own account. Only Collect can use
		// the transaction allowance, and it is charged separately.
		return r, h.moveObjectFunds(ctx, a, key, o, q)
	case "renew":
		blocks := q.Blocks
		if blocks == 0 || blocks > maxLease || o.Expiry-now > maxLease-blocks || blocks > ^uint64(0)-o.Expiry {
			return r, cc.ErrRejected
		}
		if err = schedule(ctx, h.state, key, o.Expiry, nil); err != nil {
			return r, err
		}
		o.Expiry += blocks
		r.Rent = gas.rent(o.weight(), blocks)
		if err = schedule(ctx, h.state, key, o.Expiry, o); err != nil {
			return r, err
		}
		return r, putLease(ctx, h.state, key, o)
	}
	if o.Owner != string(q.Sender) && o.Owner != string(q.Contract) {
		return r, cc.ErrRejected
	}
	switch q.Op {
	case "withdraw":
		// Same authenticated frame and owner policy as transfer and destroy.
		return r, h.moveObjectFunds(ctx, a, key, o, q)
	case "transfer":
		if _, err = ownerAddress(q.Owner); err != nil {
			return r, err
		}
		o.Owner = q.Owner
		r.Owner = q.Owner
	case "destroy":
		r.Fields = len(o.Fields)
		r.Names, r.Bytes = o.sizes()
		if err = schedule(ctx, h.state, key, o.Expiry, nil); err != nil {
			return r, err
		}
		return r, removeObject(ctx, h.state, key, o)
	case "set", "delete":
		old := o.weight()
		_, r.Found = o.Fields[q.Key]
		if q.Op == "set" {
			o.Fields[q.Key] = len(q.Value)
			names, values := o.sizes()
			if len(o.Fields) > 128 || names+values > 1<<20 {
				return r, cc.ErrRejected
			}
			if err = h.state.Set(ctx, field, q.Value); err != nil {
				return r, err
			}
		} else {
			if !r.Found {
				return r, nil
			}
			delete(o.Fields, q.Key)
			if err = h.state.Delete(ctx, field); err != nil {
				return r, err
			}
		}
		if size := o.weight(); size != old {
			if size > old {
				r.Rent = gas.rent(size-old, o.Expiry-now)
			}
			if err = schedule(ctx, h.state, key, o.Expiry, o); err != nil {
				return r, err
			}
		}
	default:
		return r, cc.ErrRejected
	}
	return r, putLease(ctx, h.state, key, o)
}

func (h *host) moveObjectFunds(ctx context.Context, contract asset.Address, key string, o *leasedObject, q cc.ObjectRequest) error {
	if h.invocation.Tx == nil && (h.x == nil || h.x.inbound == nil) {
		return cc.ErrRejected
	}
	amount, err := asset.ParseAmount(q.Amount)
	if err != nil || amount.IsZero() {
		return cc.ErrRejected
	}
	switch q.Op {
	case "deposit":
		o.Balance, err = o.Balance.Add(amount)
		if err != nil {
			return cc.ErrRejected
		}
		err = system.DebitBalance(ctx, h.state, contract, amount)
	case "withdraw":
		to, e := ownerAddress(q.To)
		if e != nil {
			return e
		}
		o.Balance, err = o.Balance.Sub(amount)
		if err != nil {
			return cc.ErrRejected
		}
		err = system.CreditBalance(ctx, h.state, to, amount)
	default:
		return cc.ErrRejected
	}
	if errors.Is(err, system.ErrFunds) {
		return cc.ErrRejected
	}
	if err != nil {
		return err
	}
	return putLease(ctx, h.state, key, o)
}
