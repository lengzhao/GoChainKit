package account

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
)

const pendingKey = "model/account/source/pending"

type sourceUsage struct{ Count, Bytes uint64 }

func (u sourceUsage) fits(n, count, size uint64) bool {
	return u.Count < count && n <= size && u.Bytes <= size-n
}
func readSourceValue(ctx context.Context, st store, key string, dst any) error {
	raw, found, err := st.Get(ctx, key)
	if err != nil || !found {
		return err
	}
	return wirecodec.Unmarshal(raw, dst)
}
func writeSourceValue(ctx context.Context, st store, key string, v any) error {
	raw, err := wirecodec.Marshal(v)
	if err != nil {
		return err
	}
	return st.Set(ctx, key, raw)
}
func (b *blockBatch) publish(ctx context.Context, tx *transaction) (Receipt, error) {
	s := b.engine.contracts.source
	h := b.sourceHeight
	fail := func(d core.TransactionDisposition, msg string) (Receipt, error) {
		return Receipt{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: errors.New(msg)}
	}
	if !s.validHeight(h) {
		return fail(core.TransactionRejected, "invalid publish height")
	}
	p, err := DecodePublish(tx.value.Args)
	if err != nil {
		return Receipt{}, err
	}
	a := p.Address()
	limit := tx.value.GasLimit
	r := Receipt{Status: StatusSuccess}
	if !intrinsic(limit, &r, [2]uint64{1, s.BaseGas}) {
		return r, nil
	}
	for _, key := range []string{SourceKey(a), "contract/deploy/" + string(ContractID(a))} {
		if _, ok, err := b.st.Get(ctx, key); err != nil {
			return Receipt{}, err
		} else if ok {
			r.Status = StatusRevert
			return r, nil
		}
	}
	n := uint64(len(p.Source))
	if !s.cost(n, limit, &r) {
		return r, nil
	}
	rec := SourceRecord{Publication: p, TxID: tx.ID(), Publisher: tx.sender, Height: h, Window: *s.Window, Due: h + *s.Window}
	var pending sourceUsage
	var ids []core.ID
	index := sourceKey("batch/v1", rec.Due)
	if err := readSourceValue(ctx, b.st, pendingKey, &pending); err != nil {
		return Receipt{}, err
	}
	if err := readSourceValue(ctx, b.st, index, &ids); err != nil {
		return Receipt{}, err
	}
	count := uint64(len(ids))
	if !b.published.fits(n, s.BlockCount, s.BlockBytes) || !pending.fits(n, s.PendingCount, s.PendingBytes) || count >= s.DueWork/s.Work || count >= s.DueABIBytes/s.ABIBytes {
		return fail(core.TransactionDeferred, "source quota exhausted")
	}
	raw, err := rec.Encode()
	if err != nil {
		return Receipt{}, err
	}
	if err = b.st.Set(ctx, SourceKey(a), raw); err != nil {
		return Receipt{}, err
	}
	if err = writeSourceValue(ctx, b.st, DueKey(rec.Due, tx.ID()), a); err != nil {
		return Receipt{}, err
	}
	if err = writeSourceValue(ctx, b.st, index, append(ids, tx.ID())); err != nil {
		return Receipt{}, err
	}
	pending.Count++
	pending.Bytes += n
	if err = writeSourceValue(ctx, b.st, pendingKey, pending); err != nil {
		return Receipt{}, err
	}
	// Speculative local work only. Reconcile against committed state after forks.
	if sink, ok := b.engine.contracts.resolver.(interface {
		Prefetch(core.ID, uint64, SourceRecord)
	}); ok {
		sink.Prefetch(b.engine.Chain(), b.engine.shard.ID, rec)
	}
	b.published.Count++
	b.published.Bytes += n
	r.Contract = string(ContractID(a))
	return r, nil
}

// Run before inbound messages, even on empty blocks. An error discards the
// entire transition, so an unavailable result cannot extend the deadline.
func (b *blockBatch) settleSources(ctx context.Context) error {
	env, ok := b.env.(model.HeightContext)
	if !ok {
		return errors.New("source protocol requires height")
	}
	h := env.Height()
	b.sourceHeight = h
	index := sourceKey("batch/v1", h)
	var ids []core.ID
	if err := readSourceValue(ctx, b.st, index, &ids); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	c := b.engine.contracts
	if c.resolver == nil {
		return errors.New("source results unavailable")
	}
	var pending sourceUsage
	if err := readSourceValue(ctx, b.st, pendingKey, &pending); err != nil {
		return err
	}
	slices.Sort(ids)
	for _, id := range ids {
		k := DueKey(h, id)
		var a asset.Address
		if err := readSourceValue(ctx, b.st, k, &a); err != nil {
			return err
		}
		raw, found, err := b.st.Get(ctx, SourceKey(a))
		if err != nil {
			return err
		}
		rec, err := DecodeSource(raw)
		if !found || err != nil || rec.TxID != id || rec.Due != h || rec.Address() != a || rec.Result.Status != Pending || pending.Count == 0 || pending.Bytes < uint64(len(rec.Source)) {
			return errors.New("inconsistent source index")
		}
		attempt := rec
		attempt.Source = bytes.Clone(rec.Source)
		result, err := c.resolver.Resolve(ctx, b.engine.Chain(), b.engine.shard.ID, attempt)
		if err != nil {
			return err
		}
		if result.Status == Pending || uint64(len(result.ABI)) > c.source.ABIBytes {
			return errors.New("invalid due result")
		}
		rec.Result = result
		raw, err = rec.Encode()
		if err != nil {
			return err
		}
		if err = b.st.Set(ctx, SourceKey(a), raw); err != nil {
			return err
		}
		if err = b.st.Delete(ctx, k); err != nil {
			return err
		}
		pending.Count--
		pending.Bytes -= uint64(len(rec.Source))
	}
	if err := b.st.Delete(ctx, index); err != nil {
		return err
	}
	if pending.Count == 0 && pending.Bytes == 0 {
		return b.st.Delete(ctx, pendingKey)
	}
	return writeSourceValue(ctx, b.st, pendingKey, pending)
}

// SourcePackage resolves against this invocation's journal, including settlements
// made before the first input. A nil package with found=true means inactive.
func (h *host) SourcePackage(ctx context.Context, id core.ID) (pkg []byte, digest string, found bool, err error) {
	c := h.contracts
	if c.source == nil {
		return
	}
	a, e := ContractAddress(id)
	if e != nil {
		return
	}
	raw, found, err := h.state.Get(ctx, SourceKey(a))
	if err != nil || !found {
		return
	}
	r, e := DecodeSource(raw)
	if e != nil || r.Address() != a || r.Compiler != c.source.Compiler || r.Runtime != c.source.Runtime {
		return nil, "", true, errors.New("invalid source binding")
	}
	if r.Result.Status != Active {
		return
	}
	loader, ok := c.resolver.(interface {
		Package(context.Context, core.ID, uint64, SourceRecord) ([]byte, error)
	})
	if !ok {
		return nil, "", true, errors.New("source package loader unavailable")
	}
	pkg, err = loader.Package(ctx, c.engine.Chain(), c.engine.shard.ID, r)
	if err == nil && len(pkg) == 0 {
		err = errors.New("empty active package")
	}

	return pkg, fmt.Sprintf("%x", r.Result.ManifestHash), true, err
}

func (h *host) SourceQuery() bool {
	_, ok := h.state.(readOnly)
	return ok && h.contracts.source != nil
}
