package network

import (
	"context"
	"github.com/lengzhao/GoChainKit/core"
)

// Handler serves one inbound request. from is the transport-authenticated
// identity of the remote peer, in the same encoding as Peers and Request; it is
// never derived from payload bytes. Handlers may use it for accounting, rate
// limiting and misbehavior attribution, but chain membership remains a separate
// check. Returned bytes are owned by the network.
type Handler func(ctx context.Context, from string, payload []byte) ([]byte, error)

// PeerView exposes only the peers reachable on this protocol.
type PeerView interface {
	core.ProtocolBound
	Peers() []string
}

// Transport carries routed messages. Only the router installs the handler.
type Transport interface {
	PeerView
	Request(context.Context, string, []byte) ([]byte, error)
	Handle(Handler) error
}

// Network transports opaque, bounded protocol messages between authenticated
// peer identities. Chain membership is checked separately from peer identity.
// Disconnect closes current connections to a peer; it does not ban it and the
// peer (or seed reconnection) may connect again. Unknown peers are not an error.
type Network interface {
	core.Lifecycle
	Transport
	Addresses() []string
	Connect(context.Context, string) error
	Disconnect(context.Context, string) error
}

// Libp2pIdentity supplies caller-owned serialized libp2p private key bytes.
// This local transport capability does not require generic signers to export keys.
type Libp2pIdentity interface {
	PrivateKey(context.Context) ([]byte, error)
}
