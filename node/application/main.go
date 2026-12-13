// Package application registers GoChainKit's ordinary main plugin.
package application

import (
	"context"
	"errors"
	"fmt"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"io"
	"time"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/app/launch"
)

type AddressProvider interface{ Addresses() []string }

type Deps struct {
	Capabilities capability.Reporter `json:"capabilities,omitempty"`
	Node         core.Node           `json:"node"`
	Networks     []AddressProvider   `json:"networks,omitempty"`
	APIs         []AddressProvider   `json:"apis,omitempty"`
}

type Main struct {
	deps Deps
	out  io.Writer
}

func init() { pluginkit.Register("node/application", New) }

func New(_ struct{}, d Deps) (*Main, error) {
	if d.Node == nil {
		return nil, fmt.Errorf("application: node required")
	}
	return &Main{deps: d}, nil
}

// SetInvocation borrows only stdout; Run releases it before returning.
func (m *Main) SetInvocation(call launch.Invocation) { m.out = call.Out }

// Run delegates resource ownership to the node and waits for it before returning.
func (m *Main) Run(ctx context.Context) error {
	out := m.out
	if out == nil {
		out = io.Discard
	}
	defer func() { m.out = nil }()
	if !capability.IsNil(m.deps.Capabilities) {
		for _, e := range m.deps.Capabilities.Capabilities() {
			level := "Capability:"
			if e.Status == capability.Degraded {
				level = "WARN capability:"
			}
			if _, err := fmt.Fprintf(out, "%s component=%s dependency=%s capability=%s status=%s reason=%s\n", level, e.Component, e.Dependency, e.Capability, e.Status, e.Reason); err != nil {
				return err
			}
		}
	}

	type report struct {
		prefix string
		source AddressProvider
	}
	var pending []report
	for _, p := range m.deps.Networks {
		pending = append(pending, report{"Listening:", p})
	}
	for _, p := range m.deps.APIs {
		pending = append(pending, report{"API:", p})
	}
	if len(pending) == 0 {
		return m.deps.Node.Run(ctx)
	}
	reportReady := func() error {
		remaining := pending[:0]
		for _, p := range pending {
			addresses := p.source.Addresses()
			if len(addresses) == 0 {
				remaining = append(remaining, p)
				continue
			}
			for _, address := range addresses {
				if _, err := fmt.Fprintln(out, p.prefix, address); err != nil {
					return err
				}
			}
		}
		pending = remaining
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- m.deps.Node.Run(runCtx) }()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	ticks := ticker.C
	for {
		select {
		case err := <-finished:
			return err
		case <-ticks:
			if err := reportReady(); err != nil {
				cancel()
				return errors.Join(err, <-finished)
			}
			if len(pending) == 0 {
				ticker.Stop()
				ticks = nil
			}
		case <-ctx.Done():
			return <-finished
		}
	}
}
