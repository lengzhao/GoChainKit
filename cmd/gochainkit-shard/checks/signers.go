package checks

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"

	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/node/assembly"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/pluginkit/build"
)

// SignersReport is `gochainkit-shard signers`: an offline audit of every
// stored canonical block of every shard a (stopped) full node executes. Three
// levels are reported separately: the producer is on the shard's authorized
// list, a proof is present, and the proof verifies under that member's key.
type SignersReport struct {
	Platform string        `json:"platform"`
	Config   string        `json:"config"`
	Shards   []ShardSigner `json:"shards"`
	Pass     bool          `json:"pass"`
}

// ShardSigner counts one shard's canonical chain from genesis to its head.
type ShardSigner struct {
	ID         uint64         `json:"id"`
	Authorized []string       `json:"authorized"` // manifest members of the shard
	Head       uint64         `json:"head"`
	HeadID     string         `json:"headId"`
	Blocks     int            `json:"blocks"`     // heights 1..Head
	Empty      int            `json:"empty"`      // deterministic empty blocks without proof
	Listed     int            `json:"listed"`     // normal blocks whose producer is authorized
	WithProof  int            `json:"withProof"`  // normal blocks carrying a proof
	Verified   int            `json:"verified"`   // normal blocks whose proof verifies
	Producers  map[string]int `json:"producers"`  // normal blocks by producer
	Violations []string       `json:"violations"` // every block failing a level
}

// blockAudit is the verdict on one block.
type blockAudit struct {
	empty, listed, proof, verified bool
	problem                        string
}

// auditBlock classifies one stored block against the authorized members of
// its shard. An empty block (no producer, no timeout certificate) must carry
// no proof; any other block must name an authorized producer and carry a
// proof that verifies over poa.Signing(header) with that member's key.
func auditBlock(ctx context.Context, members map[string]signcap.PublicKey, env composed.Envelope) blockAudit {
	var a blockAudit
	a.proof = len(env.Proof) > 0
	if composed.IsEmpty(env) {
		a.empty = true
		if a.proof {
			a.problem = "empty block carries a proof"
		}
		return a
	}
	key, ok := members[string(env.Header.Producer)]
	a.listed = ok
	switch {
	case !ok:
		a.problem = fmt.Sprintf("producer %q is not an authorized member", env.Header.Producer)
	case !a.proof:
		a.problem = "normal block without proof"
	default:
		domain, payload, e := poa.Signing(env.Header)
		if e == nil {
			e = gcked.Verifier{}.Verify(ctx, key, domain, payload, env.Proof)
		}
		a.verified = e == nil
		if e != nil {
			a.problem = fmt.Sprintf("proof does not verify under %s: %v", env.Header.Producer, e)
		}
	}
	return a
}

type offlineLedger interface {
	Start(context.Context) error
	Stop(context.Context) error
	Head(context.Context) (core.ID, error)
	Block(context.Context, core.ID) (core.Block, error)
}

// Check every configured Bolt file before opening any ledger. Otherwise
// Bolt creates missing files and recovery waits for offline dependencies.
func checkSignerFiles(plugins map[string]any) error {
	for id, raw := range plugins {
		p, _ := raw.(map[string]any)
		if p["use"] != "storage/backend/bolt" {
			continue
		}
		cfg, _ := p["config"].(map[string]any)
		path, _ := cfg["path"].(string)
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("offline audit %s: %w", id, err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("offline audit %s: expected nonempty database %q", id, path)
		}
	}
	return nil
}

func runSigners(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("signers", flag.ContinueOnError)
	config := f.String("config", "", "node.yaml of a stopped full-verification node (its databases are opened offline)")
	manifest := f.String("manifest", "", "platform manifest")
	out := f.String("report", "", "write the JSON report here")
	if e := f.Parse(args); e != nil {
		return e
	}
	if *config == "" || *manifest == "" {
		return fmt.Errorf("--config and --manifest required")
	}
	mf, e := shard.Load(*manifest)
	if e != nil {
		return e
	}
	if mf.Election != nil || mf.Governance != nil {
		return fmt.Errorf("signers requires static validator sets; use audit for election networks")
	}
	file, e := os.Open(*config)
	if e != nil {
		return e
	}
	cfg, e := assembly.Decode(file)
	if e = errors.Join(e, file.Close()); e != nil {
		return e
	}
	if err := checkSignerFiles(cfg.Plugins); err != nil {
		return err
	}
	rep := SignersReport{Platform: shard.PlatformHex(mf), Config: *config, Pass: true}
	for _, j := range mf.IDs() {
		id := shard.ShardPrefix(j) + "ledger"
		if _, ok := cfg.Plugins[id]; !ok && len(mf.Shards) == 1 {
			id = "ledger" // local verification graphs are not prefixed
		}
		sh, e := mf.Shard(j)
		if e != nil {
			return e
		}
		ss, e := auditShard(ctx, cfg.Plugins, id, sh)
		if e != nil {
			return fmt.Errorf("shard %d: %w", j, e)
		}
		ok := len(ss.Violations) == 0 && ss.Listed == ss.Blocks-ss.Empty && ss.Verified == ss.Listed
		rep.Pass = rep.Pass && ok
		mark := "ok  "
		if !ok {
			mark = "FAIL"
		}
		fmt.Printf("%s shard %d: head %d, %d blocks = %d empty (no proof) + %d normal; listed %d, with proof %d, verified %d; producers %v; violations %d\n",
			mark, j, ss.Head, ss.Blocks, ss.Empty, ss.Blocks-ss.Empty, ss.Listed, ss.WithProof, ss.Verified, ss.Producers, len(ss.Violations))
		rep.Shards = append(rep.Shards, ss)
	}
	if *out != "" {
		data, _ := json.MarshalIndent(rep, "", "  ")
		if e := os.WriteFile(*out, append(data, '\n'), 0o644); e != nil {
			return e
		}
	}
	if !rep.Pass {
		return fmt.Errorf("signer audit failed")
	}
	fmt.Println("PASS")
	return nil
}

func auditShard(ctx context.Context, plugins map[string]any, ledgerID string, s *shard.Shard) (ShardSigner, error) {
	ss := ShardSigner{ID: s.ID, Producers: map[string]int{}, Violations: []string{}}
	members := map[string]signcap.PublicKey{}
	for _, m := range s.Validators() {
		members[string(m.ID)] = m.Key
		ss.Authorized = append(ss.Authorized, string(m.ID))
	}
	ledger, result, e := build.Build[offlineLedger](ctx, plugins, ledgerID)
	if e != nil {
		return ss, fmt.Errorf("building %s: %w", ledgerID, e)
	}
	var started []core.Lifecycle
	defer func() {
		for i := len(started) - 1; i >= 0; i-- {
			_ = started[i].Stop(context.WithoutCancel(ctx))
		}
	}()
	for _, inst := range result.Instances {
		if c, ok := inst.Value.(core.Lifecycle); ok {
			if e := c.Start(ctx); e != nil {
				return ss, fmt.Errorf("start %s: %w", inst.ID, e)
			}
			started = append(started, c)
		}
	}
	id, e := ledger.Head(ctx)
	if e != nil {
		return ss, e
	}
	ss.HeadID = hex.EncodeToString([]byte(id))
	var history []composed.Envelope
	for first := true; ; first = false {
		b, e := ledger.Block(ctx, id)
		if e != nil {
			return ss, e
		}
		env, e := composed.Unwrap(b)
		if e != nil {
			return ss, e
		}
		if first {
			ss.Head = env.Header.Height
		}
		if env.Header.Height == 0 {
			break
		}
		env.Transactions = nil
		history = append(history, env)
		id = core.ID(env.Header.Parent)
	}
	roster := s.Validators()
	for i := len(history) - 1; i >= 0; i-- {
		env := history[i]
		ss.Blocks++
		name := string(env.Header.Producer)
		keys := members
		if env.Header.Version != composed.ShardHeaderVersion {
			return ss, fmt.Errorf("expected shard header")
		}
		committee, err := poa.HeaderCommittee(env.Header)
		if err != nil {
			return ss, err
		}
		if committee.Announce != nil {
			roster = committee.Announce
		}
		if !composed.IsEmpty(env) {
			idx := poa.Proposer(env.Header.Height, 0, len(roster))
			if len(env.Header.Producer) != 2 || int(binary.BigEndian.Uint16(env.Header.Producer)) != idx {
				return ss, fmt.Errorf("wrong producer at %d", env.Header.Height)
			}
			keys = map[string]signcap.PublicKey{name: roster[idx].Key}
			name = string(roster[idx].ID)
		}
		a := auditBlock(ctx, keys, env)
		switch {
		case a.empty:
			ss.Empty++
		default:
			ss.Producers[name]++
		}
		if a.listed {
			ss.Listed++
		}
		if a.proof && !a.empty {
			ss.WithProof++
		}
		if a.verified {
			ss.Verified++
		}
		if a.problem != "" {
			ss.Violations = append(ss.Violations, fmt.Sprintf("height %d %x: %s", env.Header.Height, []byte(env.ID()), a.problem))
		}
	}
	return ss, nil
}
