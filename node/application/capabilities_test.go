package application

import (
	"bytes"
	"context"
	"errors"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/pluginkit/app/launch"
	"strings"
	"testing"
)

type reportedCapabilities struct{}

func (reportedCapabilities) Capabilities() []capability.Entry {
	return []capability.Entry{
		{Component: "pool", Dependency: "protocol", Capability: "AdmissionChecker", Status: capability.Degraded, Reason: "stateless admission"},
		{Component: "api", Dependency: "observer", Capability: "HTTPObserver", Status: capability.Disabled, Reason: "not configured"},
	}
}

type immediateNode struct{ ran bool }

func (n *immediateNode) Run(context.Context) error { n.ran = true; return nil }
func TestStartupWarnsOnlyForDegradation(t *testing.T) {
	n := &immediateNode{}
	m, err := New(struct{}{}, Deps{Node: n, Capabilities: reportedCapabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	m.SetInvocation(launch.Invocation{Out: &out})
	if err = m.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !n.ran || strings.Count(out.String(), "WARN capability:") != 1 || !strings.Contains(out.String(), "capability=AdmissionChecker status=degraded") || !strings.Contains(out.String(), "capability=HTTPObserver status=disabled") {
		t.Fatal(out.String())
	}
	if m.out != nil {
		t.Fatal("invocation leaked")
	}
}
func TestCapabilityOutputFailurePreventsStartup(t *testing.T) {
	n := &immediateNode{}
	m, _ := New(struct{}{}, Deps{Node: n, Capabilities: reportedCapabilities{}})
	want := errors.New("write failed")
	m.SetInvocation(launch.Invocation{Out: failingOutput{want}})
	if err := m.Run(context.Background()); !errors.Is(err, want) || n.ran {
		t.Fatal(err, n.ran)
	}
}
