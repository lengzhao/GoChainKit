// Package message defines bounded multiplexing above one cap/network.Network handler.
package message

import (
	"context"
)

// Handler serves one routed request. from is the authenticated sender supplied
// by the underlying Network handler, never a value parsed from the frame.
type Handler func(ctx context.Context, from string, payload []byte) ([]byte, error)

// Registration exclusively owns a route. Close unregisters it, prevents new
// dispatches and waits for in-flight handlers; it is idempotent. Owners must not
// close a registration synchronously from inside its own handler.
type Registration interface{ Close() error }

// BroadcastResult reports one best-effort fan-out. Delivered counts peers that
// returned a response without error; Failed counts the rest. Responses are
// discarded: Broadcast announces data and must not be used where a reply is
// semantically required.
type BroadcastResult struct {
	Delivered, Failed int
}

// Registrar owns inbound routes. Each returned registration must be closed.
type Registrar interface {
	Register(string, Handler) (Registration, error)
}

// Requester exchanges a single message with an authenticated peer.
type Requester interface {
	Request(context.Context, string, string, []byte) ([]byte, error)
}

// Broadcaster fans out a message without collecting replies.
type Broadcaster interface {
	Broadcast(context.Context, string, []byte) (BroadcastResult, error)
}

// MessageRouter is constructed with one chain-bound Network and is its only
// Handle owner. Start/stop belong to its containing plugin lifecycle. Route IDs
// are versioned and bounded; duplicate/unknown routes fail closed. Requests and
// responses enforce configured byte, concurrency and timeout bounds, both in
// total and per sender, so one peer cannot exhaust every inbound slot. Routing
// never bypasses the Network's protocol/genesis authentication. Registration
// errors must leave the route table unchanged. Router shutdown cancels and
// joins active requests before returning.
//
// Broadcast sends one payload to every currently connected peer, bounded by
// the outgoing concurrency limit. Per-peer failures are counted, not returned;
// the error reports only invalid input, shutdown or cancellation.
type MessageRouter interface {
	Registrar
	Requester
	Broadcaster
}
