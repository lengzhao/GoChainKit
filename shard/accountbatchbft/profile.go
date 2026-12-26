// Package accountbatchbft registers account chains with ordered committee handoff.
package accountbatchbft

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"

	"github.com/lengzhao/GoChainKit/protocol/composed/batchbft/timing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/shard/account"
	"github.com/lengzhao/pluginkit"
)

const Name = "account-batchbft"
const DefaultDelaySeconds = 300
const Seats = 21

func init() {
	factory := func() (*shard.Profile, error) { return NewProfile(), nil }
	pluginkit.Register("shard/profile/"+Name, factory)
}

func NewProfile() *shard.Profile {
	p := account.Assembly{Finality: finality{}}.NewProfile()
	p.Registrations = shard.RegistrationPolicy{Order: shard.RootExecution, Authority: finality{}}
	p.Plugins.AttachedHub = "shard/attached-authority-hub"
	p.HubConfig = func(verify string) (any, error) {
		if verify != shard.VerifyFull {
			return nil, fmt.Errorf("BatchBFT requires full verification")
		}
		return map[string]any{"requireJoined": true}, nil
	}
	p.Defaults = func(m *shard.Manifest) {
		if m.DelaySeconds == 0 {
			m.DelaySeconds = DefaultDelaySeconds
		}
		cfg := timing.Config{CheckpointSlots: m.CheckpointSlots}
		if m.Election != nil {
			cfg.TermSlots = m.Election.TermSlots
		}
		cfg = cfg.Defaults()
		m.CheckpointSlots = cfg.CheckpointSlots
		if m.Election != nil {
			m.Election.TermSlots = cfg.TermSlots
		}
	}
	p.Validate = func(m *shard.Manifest) error {
		if len(m.Shards) == 0 || len(m.Shards[0].Members) != Seats || m.Quorum != 15 {
			return fmt.Errorf("BatchBFT requires 21 members and quorum 15")
		}
		return ValidateTiming(m)
	}
	return p
}

func (finality) ValidateChild(_ *shard.Shard, s *shard.Shard) error {
	if len(s.Authorization) != 32 || len(s.Members) != Seats || shardcap.CheckCommittee(s.Validators()) != nil {
		return fmt.Errorf("invalid startup authority for shard %d", s.ID)
	}
	for _, v := range s.Members {
		if len(v.Key.Bytes) != 32 || v.Key.Algorithm != shard.KeyAlgorithm {
			return fmt.Errorf("invalid startup key")
		}
	}
	return nil
}

func (finality) Derive(m *shard.Manifest, parent *shard.Shard, r shardcap.Registration, s *shard.Shard) error {
	if !parent.Initial() && (r.Activation < parent.Activation || r.Activation-parent.Activation < 3*m.Delay()) {
		return fmt.Errorf("parent startup incomplete for shard %d", r.ID)
	}
	ms, tail, err := shardcap.ReadCommittee(r.AnchorRoster)
	if err != nil || len(tail) != 0 || len(ms) != Seats || len(r.ParentBlock) != 32 || r.Parent != parent.ID {
		return fmt.Errorf("invalid startup authority for shard %d", r.ID)
	}
	for _, v := range ms {
		s.Members = append(s.Members, shard.Member{ID: string(v.ID), Key: shard.Key{Algorithm: v.Key.Algorithm, Bytes: v.Key.Bytes}})
	}
	raw, err := wirecodec.Marshal(r)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(append([]byte("batchbft/r2/registration/"), raw...))
	s.Authorization = digest[:]
	return nil
}

type finality struct{}

func (finality) ConfigureManagement(m *system.Management) { m.BatchBFTHandoff = true }

func (finality) WrapChoice(g shard.GraphScope, p map[string]any, mf *shard.Manifest) {
	p["base-choice"] = p["choice"]
	p["choice"] = g.Plugin("protocol/composed/batchbft/choice", map[string]any{"checkpointSlots": mf.CheckpointSlots, "termSlots": mf.Election.TermSlots}, map[string]string{"base": "base-choice", "members": "members", "verifier": "verifier", "references": "neighbor-hub"})
}

func (finality) Finalizer(g shard.GraphScope, p map[string]any, parts *shard.NodeParts, member, dir string) {
	p["vote-log"] = g.Plugin("storage/backend/bolt", map[string]any{"path": filepath.Join(dir, "batchbft.db")}, nil)
	deps := map[string]string{"protocol": "protocol", "ledger": "ledger", "importer": "importer", "journal": "vote-log", "peers": "network", "router": "router"}
	if member != "" {
		deps["signer"] = "signer"
		deps["sealer"] = "producer"
	}
	p["finalizer"] = g.Plugin("protocol/composed/batchbft/host", nil, deps)

	parts.Recovery = append(parts.Recovery, "finalizer")
	parts.Workers = append(parts.Workers, "finalizer")
}

// ValidateTiming also runs before the CLI creates any keys.
func ValidateTiming(m *shard.Manifest) error {
	if m.SlotSeconds <= 0 || m.SlotSeconds > 3600 || m.DelaySeconds <= 0 || m.DelaySeconds > 86400 || m.DelaySeconds%m.SlotSeconds != 0 {
		return fmt.Errorf("BatchBFT requires slotSeconds 1..3600 and delaySeconds a positive multiple up to 86400")
	}
	if m.Election == nil || m.Election.Seats != Seats {
		return fmt.Errorf("BatchBFT requires a 21-seat election")
	}
	if m.Management.PublicitySlots < m.CheckpointSlots {
		return fmt.Errorf("BatchBFT publicitySlots must cover at least one checkpoint (%d)", m.CheckpointSlots)
	}
	return (timing.Config{CheckpointSlots: m.CheckpointSlots, TermSlots: m.Election.TermSlots}).Validate(m.Delay())
}
