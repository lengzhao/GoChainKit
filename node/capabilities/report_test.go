package capabilities

import (
	"github.com/lengzhao/GoChainKit/cap/capability"
	"testing"
)

type source struct{ entries []capability.Entry }

func (s source) Capabilities() []capability.Entry { return s.entries }
func TestSnapshotIsolationAndOrdering(t *testing.T) {
	entries := []capability.Entry{{Dependency: "z", Capability: "B", Status: capability.Degraded, Reason: "fallback"}, {Dependency: "a", Capability: "A", Status: capability.Enabled}}
	s, err := New(Config{Names: []string{"pool"}}, Deps{Sources: []capability.Reporter{source{entries}}})
	if err != nil {
		t.Fatal(err)
	}
	entries[0].Reason = "mutated"
	got := s.Capabilities()
	if len(got) != 2 || got[0].Component != "pool" || got[0].Capability != "A" || got[1].Reason != "fallback" {
		t.Fatal(got)
	}
	got[0].Component = "changed"
	if s.Capabilities()[0].Component != "pool" {
		t.Fatal("mutable snapshot")
	}
	other, _ := New(Config{}, Deps{})
	if len(other.Capabilities()) != 0 {
		t.Fatal("graphs contaminated")
	}
}
func TestInvalidSource(t *testing.T) {
	for _, tc := range []struct {
		c Config
		d Deps
	}{
		{Config{}, Deps{Sources: []capability.Reporter{source{}}}},
		{Config{Names: []string{"x"}}, Deps{Sources: []capability.Reporter{nil}}},
		{Config{Names: []string{"x", "x"}}, Deps{Sources: []capability.Reporter{source{}, source{}}}},
	} {
		if _, err := New(tc.c, tc.d); err == nil {
			t.Fatal("accepted invalid source")
		}
	}
}
