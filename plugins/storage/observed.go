package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/observe"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
)

// observedDatabase reports backend failures to a StorageObserver. Errors that
// a caller callback returns, not-found results, closure and cancellation are
// not backend failures. Reads inside Update count as reads; writes and the
// commit itself count as commits.
type observedDatabase struct {
	db  capstorage.Database
	obs observe.StorageObserver
}

func benignStorageError(e error) bool {
	return e == nil || errors.Is(e, capstorage.ErrNotFound) || errors.Is(e, capstorage.ErrClosed) ||
		errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded)
}

// report counts e unless benign or returned (possibly wrapped) by the callback.
func (d observedDatabase) report(op string, e, callback error) {
	if benignStorageError(e) || callback != nil && errors.Is(e, callback) {
		return
	}
	d.obs.StorageError(op)
}
func (d observedDatabase) View(ctx context.Context, fn func(capstorage.Reader) error) error {
	var inner error
	e := d.db.View(ctx, func(r capstorage.Reader) error {
		inner = fn(observedReader{r, d})
		return inner
	})
	d.report(observe.StorageRead, e, inner)
	return e
}
func (d observedDatabase) Update(ctx context.Context, fn func(capstorage.Writer) error) error {
	var inner error
	e := d.db.Update(ctx, func(w capstorage.Writer) error {
		inner = fn(observedWriter{observedReader{w, d}, w})
		return inner
	})
	d.report(observe.StorageCommit, e, inner)
	return e
}
func (d observedDatabase) Close() error { return d.db.Close() }

type observedReader struct {
	r capstorage.Reader
	d observedDatabase
}

func (o observedReader) Namespaces() ([]string, error) {
	v, e := o.r.Namespaces()
	o.d.report(observe.StorageRead, e, nil)
	return v, e
}
func (o observedReader) HasNamespace(n string) (bool, error) {
	v, e := o.r.HasNamespace(n)
	o.d.report(observe.StorageRead, e, nil)
	return v, e
}
func (o observedReader) Get(n string, k []byte) ([]byte, error) {
	v, e := o.r.Get(n, k)
	o.d.report(observe.StorageRead, e, nil)
	return v, e
}
func (o observedReader) Scan(n string, prefix []byte, fn func([]byte, []byte) error) error {
	var inner error
	e := o.r.Scan(n, prefix, func(k, v []byte) error {
		inner = fn(k, v)
		return inner
	})
	o.d.report(observe.StorageRead, e, inner)
	return e
}

func (o observedReader) KeysAfter(n string, after []byte, limit int) ([][]byte, error) {
	pager, ok := o.r.(capstorage.KeyPager)
	if !ok {
		return nil, errors.New("backend does not support key pagination")
	}
	keys, err := pager.KeysAfter(n, after, limit)
	o.d.report(observe.StorageRead, err, nil)
	return keys, err
}

type observedWriter struct {
	observedReader
	w capstorage.Writer
}

func (o observedWriter) CreateNamespace(n string) error {
	e := o.w.CreateNamespace(n)
	o.d.report(observe.StorageCommit, e, nil)
	return e
}
func (o observedWriter) Put(n string, k, v []byte) error {
	e := o.w.Put(n, k, v)
	o.d.report(observe.StorageCommit, e, nil)
	return e
}
func (o observedWriter) Delete(n string, k []byte) error {
	e := o.w.Delete(n, k)
	o.d.report(observe.StorageCommit, e, nil)
	return e
}

func (o observedReader) StreamScan(n string, p []byte, fn func([]byte, []byte) error) error {
	r, ok := o.r.(capstorage.StreamingReader)
	if !ok {
		return fmt.Errorf("backend does not support streaming snapshots")
	}
	var inner error
	err := r.StreamScan(n, p, func(k, v []byte) error { inner = fn(k, v); return inner })
	o.d.report(observe.StorageRead, err, inner)
	return err
}
