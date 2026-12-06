package evm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
	model "github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
)

const (
	dbPrefix            = "model/evm/db/"
	rootKey             = "model/evm/root"
	identityKey         = "model/evm/identity"
	heightKey           = "model/evm/height"
	timeKey             = "model/evm/time"
	hashPrefix          = "model/evm/hash/"
	maxTransactionBytes = 1 << 20
	maxSnapshotBytes    = 64 << 20
)

// stateSession runs geth over a lazily loaded view of the parent snapshot.
// parent is nil only for genesis. meta holds the parent's model/evm/ entries
// outside the native database namespace (root, identity, height, time and the
// bounded ancestor-hash window); size is the parent's native byte budget use.
type stateSession struct {
	store  *lazyStore
	db     ethdb.Database
	trie   *triedb.Database
	state  *state.StateDB
	parent core.StateReader
	meta   map[string][]byte
	size   int
}

func newStateSession(ctx context.Context, parent core.StateReader) (*stateSession, error) {
	return newStateSessionWithLimit(ctx, parent, maxSnapshotBytes)
}

func newStateSessionWithLimit(ctx context.Context, parent core.StateReader, limit int) (*stateSession, error) {
	m := &stateSession{store: newLazyStore(ctx, parent), parent: parent, meta: map[string][]byte{}}
	root := types.EmptyRootHash
	if parent != nil {
		var err error
		if m.meta, err = namespaceMeta(ctx, parent); err != nil {
			return nil, err
		}
		if m.size, err = nativeSize(ctx, parent, limit); err != nil {
			return nil, err
		}
		raw, ok := m.meta[rootKey]
		if !ok || len(raw) != 32 {
			return nil, fmt.Errorf("evm: missing or corrupt state root")
		}
		root = common.BytesToHash(raw)
	}
	m.db = rawdb.NewDatabase(m.store)
	m.trie = triedb.NewDatabase(m.db, triedb.HashDefaults)
	st, err := state.New(root, state.NewMPTDatabase(m.trie, state.NewCodeDB(m.db)))
	if fault := m.store.fault(); fault != nil {
		err = fault
	}
	if err != nil {
		m.close()
		return nil, err
	}
	m.state = st
	return m, nil
}

// nativeSize sums the parent's native key+value bytes under dbPrefix, the
// measure the snapshot budget is defined over.
//
// This is the one remaining whole-namespace pass: the budget is a consensus
// rule over the total native image, and the parent records no running total.
// It reads sizes only (no geth database population, trie loading or diffing).
// Removing it requires persisting the total under a versioned state rule.
func nativeSize(ctx context.Context, parent core.StateReader, limit int) (int, error) {
	size := 0
	err := parent.Scan(ctx, []byte(dbPrefix), func(k, v []byte) error {
		size += len(k) - len(dbPrefix) + len(v)
		if size > limit {
			return errBudget
		}
		return nil
	})
	return size, err
}

var errBudget = fmt.Errorf("evm: state budget exceeded")

// namespaceMeta collects every parent key under model/evm/ except the native
// database namespace, without scanning that namespace: it visits the exact
// keys on the path to dbPrefix and every sibling prefix branching off it.
func namespaceMeta(ctx context.Context, parent core.StateReader) (map[string][]byte, error) {
	const namespace = "model/evm/"
	skip := dbPrefix[len(namespace):]
	out := map[string][]byte{}
	collect := func(k, v []byte) error { out[string(k)] = v; return nil }
	for i := 0; i < len(skip); i++ {
		base := namespace + skip[:i]
		v, err := parent.Get(ctx, []byte(base))
		if err == nil {
			out[base] = v
		} else if !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		for c := 0; c < 256; c++ {
			if byte(c) == skip[i] {
				continue
			}
			if err := parent.Scan(ctx, append([]byte(base), byte(c)), collect); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// stateError reports a parent read fault in preference to geth's own error,
// since geth may have observed that fault only as a missing value.
func (m *stateSession) stateError() error {
	if fault := m.store.fault(); fault != nil {
		return fault
	}
	return m.state.Error()
}

func (m *stateSession) close() { _ = m.trie.Close(); _ = m.db.Close() }

func (m *stateSession) commit(ctx context.Context, rules params.Rules, height uint64) (map[string][]byte, error) {
	return m.commitWithLimit(ctx, rules, height, maxSnapshotBytes)
}

// commitWithLimit finalizes the session and returns the root plus every native
// entry written during it. Entries inherited unchanged from the parent are not
// re-exported; for genesis (no parent) this is the full image. The budget is
// enforced over the full resulting image: parent size plus the net delta.
func (m *stateSession) commitWithLimit(ctx context.Context, rules params.Rules, height uint64, limit int) (map[string][]byte, error) {
	root, err := m.state.Commit(rules, height)
	if err != nil {
		return nil, err
	}
	if root != types.EmptyRootHash {
		if err = m.trie.Commit(root, false); err != nil {
			return nil, err
		}
	}
	if err = m.store.fault(); err != nil {
		return nil, err
	}
	out := map[string][]byte{rootKey: bytes.Clone(root[:])}
	size := m.size
	for k, v := range m.store.localWrites() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		old, existed, err := m.store.parentGet([]byte(k))
		if err != nil {
			return nil, err
		}
		if existed {
			size += len(v) - len(old)
		} else {
			size += len(k) + len(v)
		}
		out[dbPrefix+k] = v
	}
	for _, k := range m.store.localDeletes() {
		old, existed, err := m.store.parentGet([]byte(k))
		if err != nil {
			return nil, err
		}
		if existed {
			size -= len(k) + len(old)
		}
	}
	if size > limit {
		return nil, errBudget
	}
	return out, ctx.Err()
}

// changes diffs the finalized entries against the parent by key. next holds
// the root, the session's native writes and all non-native namespace entries;
// unchanged native entries are implicitly retained. Only this model's
// namespace can be removed; unrelated parent state is borrowed.
func (m *stateSession) changes(next map[string][]byte) (model.Transition, error) {
	tr := model.Transition{Writes: make(map[string][]byte)}
	for k, v := range next {
		var old []byte
		if strings.HasPrefix(k, dbPrefix) {
			var err error
			if old, _, err = m.store.parentGet([]byte(k[len(dbPrefix):])); err != nil {
				return model.Transition{}, err
			}
		} else {
			old = m.meta[k]
		}
		if !bytes.Equal(old, v) {
			tr.Writes[k] = v
		}
	}
	for k := range m.meta {
		if _, exists := next[k]; !exists {
			tr.Deletes = append(tr.Deletes, k)
		}
	}
	for _, k := range m.store.localDeletes() {
		_, existed, err := m.store.parentGet([]byte(k))
		if err != nil {
			return model.Transition{}, err
		}
		if existed {
			tr.Deletes = append(tr.Deletes, dbPrefix+k)
		}
	}
	sort.Strings(tr.Deletes)
	return tr, m.store.fault()
}

func (e *Engine) Genesis(ctx context.Context) (map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m, err := newStateSession(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer m.close()
	addresses := make([]string, 0, len(e.cfg.Allocations))
	for address := range e.cfg.Allocations {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)
	for _, address := range addresses {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		a := e.cfg.Allocations[address]
		addr := common.HexToAddress(address)
		balance, _ := decimal(a.Balance)
		amount, _ := uint256.FromBig(balance)
		m.state.SetBalance(addr, amount, tracing.BalanceIncreaseGenesisBalance)
		m.state.SetNonce(addr, a.Nonce, tracing.NonceChangeGenesis)
		if len(a.Code) > 0 {
			m.state.SetCode(addr, a.Code, tracing.CodeChangeGenesis)
		}
		keys := make([]string, 0, len(a.Storage))
		for k := range a.Storage {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			m.state.SetState(addr, common.HexToHash(k), common.HexToHash(a.Storage[k]))
		}
	}
	// Match geth's genesis flush: empty-account pruning is a transaction rule,
	// not a reason to discard explicitly allocated genesis storage/accounts.
	out, err := m.commit(ctx, params.Rules{}, 0)
	if err != nil {
		return nil, err
	}
	out[identityKey] = bytes.Clone(e.identity)
	out[heightKey] = binary.BigEndian.AppendUint64(nil, 0)
	out[timeKey] = binary.BigEndian.AppendUint64(nil, 0)
	return out, nil
}

func (e *Engine) restore(ctx context.Context, parent core.StateReader) (*stateSession, error) {
	var get = func(k string) ([]byte, error) {
		v, err := parent.Get(ctx, []byte(k))
		if errors.Is(err, core.ErrNotFound) {
			return nil, nil
		}
		return v, err
	}
	identity, err := get(identityKey)
	if err != nil {
		return nil, err
	}
	height, err := get(heightKey)
	if err != nil {
		return nil, err
	}
	timestamp, err := get(timeKey)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(identity, e.identity) || len(height) != 8 || len(timestamp) != 8 {
		return nil, fmt.Errorf("evm: foreign or corrupt state metadata")
	}
	return newStateSession(ctx, parent)
}
