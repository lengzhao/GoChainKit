package batchbft

import "testing"

func TestStartupCheckpoints(t *testing.T) {
	s := schedule{ChoiceConfig{CheckpointSlots: 24, TermSlots: 240}, 120}
	fixture := setup(t)
	p := fixture.point
	for _, want := range []uint64{23, 47, 71, 95, 119, 120, 143, 167, 191, 215, 239, 263} {
		p.Version = s.version(p.F)
		p.H = want
		_, err := NewCommittee(p, fixture.set, fixture.verify)
		must(t, err)
		bad := p
		if p.F < 120 {
			bad.Version = s.version(120)
		} else {
			bad.Version = s.version(0)
		}
		if _, err := NewCommittee(bad, fixture.set, fixture.verify); err == nil {
			t.Fatalf("wrong phase accepted at F%d", p.F)
		}
		if p.F == 119 {
			bad = p
			bad.H = 143
			if _, err := NewCommittee(bad, fixture.set, fixture.verify); err == nil {
				t.Fatal("skipped handoff")
			}
			if h, ok := (schedule{ChoiceConfig: s.ChoiceConfig}).next(119); !ok || h != 143 {
				t.Fatal("changed initial shard")
			}
		}
		p.F = want
	}
}

func TestConfiguredCheckpointGrid(t *testing.T) {
	for _, tc := range []struct{ b, k, term uint64 }{
		{24, 150, 480}, {24, 60, 240}, {8, 75, 320}, {5, 12, 50}, {2, 2, 6},
	} {
		cfg := ChoiceConfig{CheckpointSlots: tc.b, TermSlots: tc.term}
		must(t, cfg.Validate(tc.k))
		for _, handoff := range []uint64{0, 2 * tc.k} {
			s := schedule{cfg, handoff}
			f := uint64(0)
			for h := uint64(1); h < 2*tc.term; h++ {
				want := (h+1)%tc.b == 0 || h == handoff
				if s.isCheckpoint(h) != want {
					t.Fatalf("%+v H=%d", s, h)
				}
				if !want {
					if _, ok := s.next(h); ok {
						t.Fatalf("accepted invalid F%d", h)
					}
					continue
				}
				if got, ok := s.next(f); !ok || got != h || (f+1)/tc.term != h/tc.term {
					t.Fatalf("%+v F%d got %d want %d", s, f, got, h)
				}
				f = h
			}
		}
	}
	s := schedule{ChoiceConfig: ChoiceConfig{CheckpointSlots: 8, TermSlots: 80}}
	if _, ok := s.next(^uint64(0)); ok {
		t.Fatal("overflow")
	}
}

func TestConfiguredCommitteeBoundary(t *testing.T) {
	f := setup(t)
	cfg := ChoiceConfig{CheckpointSlots: 24, TermSlots: 480}
	s := schedule{cfg, 300}
	p := f.point
	p.F, p.H, p.Version = 287, 300, s.version(287)
	_, err := NewCommitteeWithTiming(p, f.set, f.verify, cfg, 150, true)
	must(t, err)
	_, err = NewCommitteeWithTiming(p, f.set, f.verify, cfg, 151, true)
	reject(t, err)
	_, err = NewCommittee(p, f.set, f.verify)
	reject(t, err)
	p.F, p.H, p.Version = 300, 311, s.version(300)
	_, err = NewCommitteeWithTiming(p, f.set, f.verify, cfg, 150, true)
	must(t, err)
	p.Term = 1
	_, err = NewCommitteeWithTiming(p, f.set, f.verify, cfg, 150, true)
	reject(t, err)
}
