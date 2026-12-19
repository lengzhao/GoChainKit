package network

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/libp2p/go-libp2p/core/control"
	net "github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

// banSet is also the libp2p connection gater. Its lock serializes durable
// updates with connection decisions; malformed or unreadable state fails closed.
type banSet struct {
	mu    sync.RWMutex
	path  string
	peers map[peer.ID]bool
}

func loadBans(path string) (*banSet, error) {
	b := &banSet{path: path, peers: map[peer.ID]bool{}}
	if path == "" {
		return b, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return nil, err
	}
	var ids []string
	if len(data) > 1<<20 {
		return nil, fmt.Errorf("network: ban file too large")
	}
	if err = wirecodec.Unmarshal(data, &ids); err != nil {
		return nil, fmt.Errorf("network: invalid ban file: %w", err)
	}
	if ids == nil || len(ids) > 10000 {
		return nil, fmt.Errorf("network: invalid ban list")
	}
	for _, s := range ids {
		id, e := peer.Decode(s)
		if e != nil {
			return nil, fmt.Errorf("network: invalid banned peer: %w", e)
		}
		b.peers[id] = true
	}
	return b, nil
}
func (b *banSet) allowed(p peer.ID) bool                           { b.mu.RLock(); defer b.mu.RUnlock(); return !b.peers[p] }
func (b *banSet) InterceptPeerDial(p peer.ID) bool                 { return b.allowed(p) }
func (b *banSet) InterceptAddrDial(p peer.ID, _ ma.Multiaddr) bool { return b.allowed(p) }
func (*banSet) InterceptAccept(net.ConnMultiaddrs) bool            { return true }
func (b *banSet) InterceptSecured(_ net.Direction, p peer.ID, _ net.ConnMultiaddrs) bool {
	return b.allowed(p)
}
func (b *banSet) InterceptUpgraded(c net.Conn) (bool, control.DisconnectReason) {
	return b.allowed(c.RemotePeer()), 0
}
func (b *banSet) update(id peer.ID, ban bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.path == "" {
		return fmt.Errorf("network: banFile required for persistent bans")
	}
	if ban && !b.peers[id] && len(b.peers) >= 10000 {
		return fmt.Errorf("network: ban list full")
	}
	ids := make([]string, 0, len(b.peers)+1)
	for p := range b.peers {
		if p != id {
			ids = append(ids, p.String())
		}
	}
	if ban {
		ids = append(ids, id.String())
	}
	sort.Strings(ids)
	data, err := wirecodec.Marshal(ids)
	if err != nil {
		return err
	}
	dir := filepath.Dir(b.path)
	f, err := os.CreateTemp(dir, ".bans-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(name, b.path); err != nil {
		return err
	}
	// Update memory after rename even if syncing the directory fails, so the
	// live policy never diverges from the file just installed.
	if ban {
		b.peers[id] = true
	} else {
		delete(b.peers, id)
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
func (t *Transport) Ban(ctx context.Context, raw string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id, err := peer.Decode(raw)
	if err != nil {
		return err
	}
	if err = t.bans.update(id, true); err != nil {
		if !t.bans.allowed(id) {
			return errors.Join(err, t.Disconnect(context.WithoutCancel(ctx), raw))
		}
		return err
	}
	return t.Disconnect(context.WithoutCancel(ctx), raw)
}
func (t *Transport) Unban(ctx context.Context, raw string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id, err := peer.Decode(raw)
	if err != nil {
		return err
	}
	return t.bans.update(id, false)
}
