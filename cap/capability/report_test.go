package capability

import "testing"

type nilReporter struct{}

func (*nilReporter) Capabilities() []Entry { panic("typed nil called") }
func TestOptionalAndTypedNil(t *testing.T) {
	var p *nilReporter
	if !IsNil(p) {
		t.Fatal("typed nil not recognized")
	}
	if e := Optional("observer", "HTTPObserver", p); e.Status != Disabled {
		t.Fatal(e)
	}
	if e := Check("pool", "ExecutableMempool", false, true, "fallback"); e.Status != Degraded {
		t.Fatal(e)
	}
	if e := Check("pool", "ExecutableMempool", true, true, "fallback"); e.Status != Enabled || e.Reason != "" {
		t.Fatal(e)
	}
}
