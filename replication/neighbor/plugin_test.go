package neighbor

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

func pluginLayout() *shardcap.Layout {
	return &shardcap.Layout{Shard: self, Delay: 3, PairMessages: 1, Chains: shardcap.Table([]uint64{0, 0}, []core.ID{core.ID(make([]byte, 32)), core.ID(make([]byte, 32))})}
}

func TestServiceConfig(t *testing.T) {
	f := newFixture(0)
	deps := ServiceDeps{Verifier: f.v, Backend: backend.NewMemory()}
	for name, c := range map[string]ServiceConfig{
		"no layout":     {Endpoints: map[string][]string{"1": {"http://x"}}},
		"not neighbor":  {Layout: pluginLayout(), Endpoints: map[string][]string{"1": {"http://x"}, "5": {"http://y"}}},
		"no endpoints":  {Layout: pluginLayout()},
		"bad url":       {Layout: pluginLayout(), Endpoints: map[string][]string{"1": {"ftp://x"}}},
		"bad interval":  {Layout: pluginLayout(), Endpoints: map[string][]string{"1": {"http://x"}}, Interval: "-1s"},
		"invalid shard": {Layout: pluginLayout(), Endpoints: map[string][]string{"zero": {"http://x"}}},
	} {
		if _, e := NewService(c, deps); e == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, e := NewService(ServiceConfig{Layout: pluginLayout(), Endpoints: map[string][]string{"1": {"http://x"}}}, ServiceDeps{Verifier: f.v}); e == nil {
		t.Fatal("missing backend accepted")
	}
}

func TestServiceLazyStartAndPrefetch(t *testing.T) {
	f := newFixture(5)
	srv := httptest.NewServer(Handler(Static(map[uint64]Serving{nbr: f.a}), 2))
	defer srv.Close()
	svc, e := NewService(ServiceConfig{Layout: pluginLayout(), Endpoints: map[string][]string{"1": {srv.URL}}, Interval: "5ms"}, ServiceDeps{Verifier: f.v, Backend: backend.NewMemory()})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A query before Start opens the archive (ledger recovery runs first).
	if _, e := svc.Reference(ctx, nbr, 1); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("before prefetch: %v", e)
	}
	if svc.Sync() == nil || svc.Start(ctx) != nil {
		t.Fatal("lazy start")
	}
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		id, e := svc.Reference(ctx, nbr, 5)
		if e == nil {
			if id != f.a.canon[5] {
				t.Fatal("wrong reference")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("prefetch never reached slot 5: %v", e)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if e := svc.VerifyReference(ctx, nbr, 5, f.a.canon[5], f.a.canon[4]); e != nil {
		t.Fatal(e)
	}
	// The provider is scoped to shard 0: other shards are not asked.
	p := svc.providers[0]
	if _, e := p.Height(ctx, 2, 1); !errors.Is(e, ErrUnavailable) {
		t.Fatal("scoped provider answered another shard")
	}
	cancel()
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if e := svc.Stop(context.Background()); e != nil {
		t.Fatal(e)
	}
}

type draftLedger struct {
	core.ChainStore
	top    uint64
	target core.ID
}

func (l *draftLedger) Head(context.Context) (core.ID, error) {
	if l.top == 42 {
		return l.target, nil
	}
	return "tip", nil
}
func (l *draftLedger) LedgerHeight(context.Context, core.ID) (uint64, error) { return l.top, nil }
func (l *draftLedger) AncestorAt(_ context.Context, anchor core.ID, height uint64) (core.ID, error) {
	if anchor != "tip" || height != 42 {
		return "", core.ErrNotFound
	}
	return l.target, nil
}

func TestFullDraftRejectsStalePlaceholderReference(t *testing.T) {
	ledger := &draftLedger{top: 42, target: "placeholder"}
	l := &Local{chain: ledger}
	h := Header{Height: 42, ID: "placeholder", Placeholder: true}
	check := func(delay uint64, ready bool) {
		t.Helper()
		err := l.CheckDraft(context.Background(), h, delay)
		if (err == nil) != ready || err != nil && !errors.Is(err, ErrUnavailable) {
			t.Fatalf("ledger=%+v header=%+v K=%d: %v", ledger, h, delay, err)
		}
	}
	check(2, false)
	check(1, true) // never require the very slot being built
	ledger.top++
	check(2, true) // a successor may itself be a placeholder
	ledger.target = "signed"
	check(2, false) // archive still returns the old hash
	h.ID, h.Placeholder = "signed", false
	ledger.top--
	check(2, true)
}

// Reproduce a slot-42 switch while the neighbor archive is a poll behind
// the in-process ledger. A proposal at 44 must not sign the displaced hash.
func TestFullDraftWaitsForArchiveAfterSameHeightSwitch(t *testing.T) {
	ctx := context.Background()
	f := newFixture(42)
	archive := f.sync(t, nil, f.honest("local"))
	if err := archive.Prefetch(ctx); err != nil {
		t.Fatal(err)
	}
	old := f.a.canon[42]
	replacement := f.a.add(f.a.canon[41], msgs(42), blockOpt{view: 1, salt: "replacement", canonical: true})
	ledger := &draftLedger{top: 42, target: replacement}
	svc := Service{cfg: Config{Delay: 2}, sync: archive, hub: &Hub{shards: map[uint64]shardcap.LocalChain{nbr: &Local{chain: ledger}}}}
	if id, err := svc.Reference(ctx, nbr, 42); id != "" || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("signed stale reference %x: %v", id, err)
	}
	if err := archive.Prefetch(ctx); err != nil {
		t.Fatal(err)
	}
	if id, err := svc.Reference(ctx, nbr, 42); err != nil || id != replacement {
		t.Fatalf("did not resume on replacement %x: %v", id, err)
	}
	if err := svc.VerifyReference(ctx, nbr, 42, old, f.a.canon[41]); !errors.Is(err, ErrNotCanonical) {
		t.Fatalf("accepted stale reference: %v", err)
	}
}

type cachedCodec struct{ shardcap.NeighborCodec }

func (cachedCodec) CachedOutput(id core.ID, hop uint64) ([][]byte, bool) {
	return [][]byte{[]byte("executed")}, id == "block" && hop == 2
}
func TestDirectHubOutput(t *testing.T) {
	// No block reader or paged provider. A hit must only read ledger metadata.
	l := &Local{chain: &draftLedger{top: 42}, codec: cachedCodec{}}
	h := shardcap.NeighborHeader{ID: "block", Height: 42, Shard: 1}
	items, hit, err := l.ExecutedOutput(context.Background(), h, 2)
	if err != nil || !hit || string(items[0]) != "executed" {
		t.Fatal(hit, err)
	}
	h.Height++
	if _, _, err = l.ExecutedOutput(context.Background(), h, 2); err == nil {
		t.Fatal("mismatched ledger accepted")
	}
}

func TestHubRegistrationLifetime(t *testing.T) {
	var hub shardcap.NeighborHub = new(Hub)
	release, err := hub.Register(7, new(Local))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.Register(7, new(Local)); err == nil {
		t.Fatal("duplicate accepted")
	}
	release()
	if _, err := hub.Lookup(7); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	next := new(Local)
	done, err := hub.Register(7, next)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	release()
	if got, err := hub.Lookup(7); err != nil || got != next {
		t.Fatal("stale release removed new registration", err)
	}
}

type candidateOnly struct {
	Verifier
	trial Verifier
}

func (v candidateOnly) CandidateVerifier(*shardcap.NeighborUpdate) (Verifier, error) {
	return v.trial, nil
}
func (v candidateOnly) Verify(context.Context, uint64, []byte, Header) (Header, error) {
	return Header{}, shardcap.ErrUnavailable
}

func TestArchivedNeighborStagedReplay(t *testing.T) {
	f := newFixture(1)
	f.cfg.Neighbors = nil
	y := f.sync(t, openBolt(t))
	id := f.a.canon[1]
	if err := y.store.putHeader(t.Context(), Header{Shard: nbr, ID: id, Raw: f.a.raws[id]}); err != nil {
		t.Fatal(err)
	}
	v := candidateOnly{Verifier: f.v, trial: f.v}
	y.v = v
	svc := Service{cfg: f.cfg, sync: y, v: v}
	u := &shardcap.NeighborUpdate{Added: []shardcap.Spec{{ID: nbr}}}
	for _, commit := range []bool{false, true} {
		finish, err := svc.adopt(t.Context(), u)
		if err != nil {
			t.Fatal(err)
		}
		if len(y.Neighbors()) != 0 || len(y.srcs) != 0 {
			t.Fatal("candidate visible before commit")
		}
		finish(commit)
		if !commit && (len(y.Neighbors()) != 0 || len(y.srcs) != 0) {
			t.Fatal("aborted candidate visible")
		}
	}
	if _, ok := y.header(nbr, id); !ok || len(y.srcs) != 1 {
		t.Fatal("archive not replayed")
	}
}

type recoveryChain struct {
	shardcap.LocalChain
	chain *fakeChain
}

func (c recoveryChain) LocalCandidate(ctx context.Context, h uint64) (shardcap.NeighborCandidate, error) {
	v, err := c.chain.Height(ctx, h)
	return shardcap.NeighborCandidate(v), err
}
func (c recoveryChain) Block(ctx context.Context, id core.ID) ([]byte, error) {
	return c.chain.Block(ctx, id)
}

func TestLinkedColdArchive(t *testing.T) {
	f := newFixture(7)
	hub := new(Hub)
	if _, err := hub.Register(nbr, recoveryChain{chain: f.a}); err != nil {
		t.Fatal(err)
	}
	f.cfg.hub = hub
	f.cfg.MaxAncestry = 2
	f.cfg.Neighbors[0].Activation = 11
	s := f.sync(t, nil)
	ctx := context.WithValue(t.Context(), publishing{}, hub)
	ids := f.a.canon
	if _, err := s.Header(ctx, nbr, ids[7]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unbounded direct fetch: %v", err)
	}
	if err := s.VerifyReference(ctx, nbr, 18, ids[7], ids[6]); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if _, ok := s.header(nbr, id); !ok {
			t.Fatalf("missing header %x", id)
		}
	}
	if err := s.VerifyReference(ctx, nbr, 18, ids[6], ids[5]); err == nil {
		t.Fatal("accepted wrong height")
	}
}

func TestJoinedHubRegistrationWindow(t *testing.T) {
	h := &Hub{requireJoined: true}
	release, err := h.Register(2, new(Local))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// A prefetch between graph preparation and KV.Start must never touch Local.
	_, err = (hubProvider{hub: h, shard: 2}).Height(t.Context(), 2, 0)
	if !errors.Is(err, ErrUnavailable) || localFault(err) {
		t.Fatal(err)
	}
}
