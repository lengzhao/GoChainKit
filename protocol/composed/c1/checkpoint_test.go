package c1

import "testing"

func TestStartupCheckpoints(t *testing.T) {
	fixture := setup(t)
	p := fixture.point
	for _, want := range []uint64{23, 47, 71, 95, 119, 120, 143, 167, 191, 215, 239, 263} {
		p.Version = checkpointVersion(p.F, true)
		p.H = want
		_, err := NewCommittee(p, fixture.set, fixture.verify)
		must(t, err)
		bad := p
		if p.F < 120 {
			bad.Version = regularVersion
		} else {
			bad.Version = startupVersion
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
			if h, ok := nextCheckpoint(119, false); !ok || h != 143 {
				t.Fatal("changed initial shard")
			}
		}
		p.F = want
	}
}
