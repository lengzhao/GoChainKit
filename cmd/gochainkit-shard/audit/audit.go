package audit

// Offline election audit (validator-election.md): reads the chain databases
// of stopped members, never a network, and checks from block bytes alone
//
//   - every canonical block's position: the member set its consensus field
//     names (genesis set, or the set announced at the first block of a new
//     set), the scheduled producer, and the producer's seal verified with
//     that set's key; placeholder blocks carry no producer or seal;
//   - confirmation depth derived from ordinary producer signatures;
//   - agreement of all members' canonical chains up to the lowest finalized
//     height;
//   - a restart checkpoint: the finality committed at a block before the
//     restart stays canonical and later confirmations advance;
//   - cross-shard votes, one by one: the source receipt and envelope, the
//     target's recorded outcome, and the voter's shares or balance and the
//     vault before and after the crediting block.
//
// It also runs the same checks on altered copies (a seal removed, a
// headers that grow without finality) and
// requires each to fail.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/node/assembly"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/shard"
	bolt "go.etcd.io/bbolt"
)

// auditDB is one member's chain database opened read-only.
type auditDB struct {
	member string
	db     *bolt.DB
	ids    []core.ID // canonical IDs by height
	blocks []composed.Envelope
}

func openAuditDB(path, member string) (*auditDB, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, fmt.Errorf("expected nonempty database %q", path)
	}
	db, e := bolt.Open(path, 0o400, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if e != nil {
		return nil, fmt.Errorf("%s: %w", path, e)
	}
	a := &auditDB{member: member, db: db}
	e = db.View(func(tx *bolt.Tx) error {
		c, bl := tx.Bucket([]byte("canonical")), tx.Bucket([]byte("blocks"))
		if c == nil || bl == nil {
			return fmt.Errorf("not a chain database")
		}
		return c.ForEach(func(k, v []byte) error {
			if len(k) != 8 || len(v) != 32 {
				return fmt.Errorf("corrupt canonical index")
			}
			if h := beUint64(k); h != uint64(len(a.ids)) {
				return fmt.Errorf("canonical index gap at %d", h)
			}
			var raw []byte
			if e := gob.NewDecoder(bytes.NewReader(bl.Get(v))).Decode(&raw); e != nil {
				return fmt.Errorf("block %x: %w", v[:4], e)
			}
			var env composed.Envelope
			if e := wirecodec.Unmarshal(raw, &env); e != nil {
				return fmt.Errorf("block %x: %w", v[:4], e)
			}
			if env.ID() != core.ID(v) {
				return fmt.Errorf("block %x: stored under another ID", v[:4])
			}
			a.ids, a.blocks = append(a.ids, core.ID(v)), append(a.blocks, env)
			return nil
		})
	})
	if e == nil && len(a.ids) == 0 {
		e = errors.New("missing genesis")
	}
	if e != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", member, e)
	}
	return a, nil
}

func beUint64(b []byte) uint64 {
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return v
}

// state returns the state after canonical block h.
func (a *auditDB) state(h uint64) (core.StateReader, error) {
	var tree statetree.NodeID
	e := a.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket([]byte("stateRoots")).Get([]byte(a.ids[h]))
		if v == nil {
			return fmt.Errorf("state of height %d pruned", h)
		}
		return gob.NewDecoder(bytes.NewReader(v)).Decode(&tree)
	})
	if e != nil {
		return nil, e
	}
	return statetree.NewReader(boltNodes{a.db}, tree, ""), nil
}

type boltNodes struct{ db *bolt.DB }

func (n boltNodes) Node(_ context.Context, id statetree.NodeID) ([]byte, error) {
	var out []byte
	e := n.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket([]byte("nodes")).Get(id[:])
		if v == nil {
			return statetree.ErrMissing
		}
		out = bytes.Clone(v)
		return nil
	})
	return out, e
}

// receipts returns the receipts of canonical block h.
func (a *auditDB) receipts(h uint64) ([]core.Receipt, error) {
	var r core.ExecutionResult
	e := a.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket([]byte("results")).Get([]byte(a.ids[h]))
		if v == nil {
			return fmt.Errorf("no result for height %d", h)
		}
		return gob.NewDecoder(bytes.NewReader(v)).Decode(&r)
	})
	return r.Receipts, e
}

// Block audit.

type setInfo struct {
	announced   [32]byte
	ID          string   `json:"id"`
	Members     []string `json:"members"`
	From        uint64   `json:"from"` // first height signed by this set
	Normal      int      `json:"normalBlocks"`
	Placeholder int      `json:"placeholderBlocks"`
	// Term and Keys come from the term snapshot in state.
	// PlaceholderBy counts placeholder blocks by the member the schedule assigned.
	PlaceholderBy map[string]int `json:"placeholderBy,omitempty"`
	Term          string         `json:"term,omitempty"`
	Keys          []string       `json:"keys,omitempty"`
}

type blockRow struct {
	Height      uint64 `json:"height"`
	ID          string `json:"id"`
	Set         string `json:"set"`
	Announce    bool   `json:"announce,omitempty"`
	Producer    string `json:"producer"`
	Placeholder bool   `json:"placeholder,omitempty"`
	Seal        string `json:"seal"`
	Finalized   uint64 `json:"finalized"`
}

type chainAudit struct {
	Head      uint64         `json:"head"`
	Finalized poa.Checkpoint `json:"-"`
	FinalH    uint64         `json:"finalizedHeight"`
	FinalID   string         `json:"finalizedId"`
	Sets      []*setInfo     `json:"sets"`
	Seals     int            `json:"sealsVerified"`
	rows      []blockRow
	setAt     []int // set index per height
	finalAt   []poa.Finality
}

func shortID(id []byte) string { return hex.EncodeToString(id)[:16] }

func memberIDs(ms []valcap.Member) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = string(m.ID)
	}
	return out
}

// auditChain verifies blocks[1:] from the genesis set; the first error is
// returned with the audit so far.
func auditChain(ctx context.Context, genesis []valcap.Member, ids []core.ID, blocks []composed.Envelope) (*chainAudit, error) {
	v := gcked.Verifier{}
	sets := [][]valcap.Member{genesis}
	setIDs := [][32]byte{[32]byte([]byte(shardcap.SetID(genesis)))}
	a := &chainAudit{Sets: []*setInfo{{ID: shortID(setIDs[0][:]), Members: memberIDs(genesis), From: 1}}, setAt: []int{0}}
	if blocks[0].Header.Type != composed.ShardBlockType {
		return a, fmt.Errorf("expected shard genesis")
	}
	a.finalAt = []poa.Finality{{Finalized: poa.Checkpoint{ID: []byte(ids[0])}}}
	cur := 0
	var confirmations poa.Confirmations
	for h := 1; h < len(blocks); h++ {
		b := blocks[h]
		fail := func(f string, x ...any) (*chainAudit, error) {
			return a, fmt.Errorf("height %d: %s", h, fmt.Sprintf(f, x...))
		}
		if b.Header.Type != composed.ShardBlockType {
			return fail("expected shard header")
		}
		if b.Header.Height != uint64(h) || !bytes.Equal(b.Header.Parent, []byte(ids[h-1])) {
			return fail("does not extend the canonical parent")
		}
		c, e := poa.HeaderCommittee(b.Header)
		if e != nil {
			return fail("%v", e)
		}
		row := blockRow{Height: uint64(h), ID: shortID([]byte(ids[h])), Set: shortID(c.MemberSet[:])}
		if c.MemberSet != setIDs[cur] {
			if c.Announce == nil {
				return fail("member set changes without an announcement")
			}
			sets, setIDs = append(sets, c.Announce), append(setIDs, c.MemberSet)
			cur = len(sets) - 1
			a.Sets = append(a.Sets, &setInfo{announced: c.MemberSet, ID: shortID(c.MemberSet[:]), Members: memberIDs(c.Announce), From: uint64(h)})
			row.Announce = true
		} else if c.Announce != nil {
			return fail("announcement of the unchanged set")
		}
		ms, si := sets[cur], a.Sets[cur]
		if int(binary.BigEndian.Uint16(b.Header.Consensus)) != len(ms) {
			return fail("committee size mismatch")
		}
		a.setAt = append(a.setAt, cur)
		if c.Height != uint64(h) {
			return fail("consensus height %d", c.Height)
		}
		if composed.IsPlaceholder(b) {
			if len(b.Proof) != 0 {
				return fail("placeholder block carries a seal")
			}
			row.Placeholder, row.Seal, row.Producer = true, "none (placeholder)", "-"
			si.Placeholder++
			if si.PlaceholderBy == nil {
				si.PlaceholderBy = map[string]int{}
			}
			si.PlaceholderBy[string(ms[poa.Proposer(uint64(h), c.View, len(ms))].ID)]++
		} else {
			m := ms[poa.Proposer(uint64(h), c.View, len(ms))]
			if len(b.Header.Producer) != 2 || int(binary.BigEndian.Uint16(b.Header.Producer)) != poa.Proposer(uint64(h), 0, len(ms)) {
				return fail("invalid producer index")
			}
			row.Producer = string(m.ID)

			if len(b.Proof) == 0 {
				return fail("normal block without seal")
			}
			domain, payload, e := poa.Signing(b.Header)
			if e != nil {
				return fail("%v", e)
			}
			if e := v.Verify(ctx, m.Key, domain, payload, b.Proof); e != nil {
				return fail("seal of %s: %v", m.ID, e)
			}
			row.Seal = "ok " + string(m.ID) + " key " + hex.EncodeToString(m.Key.Bytes)[:12]
			si.Normal++
			a.Seals++
		}

		i := h
		cp, err := confirmations.Update(ctx, b, func(id core.ID) (composed.Envelope, error) {
			i--
			if i < 0 || ids[i] != id {
				return composed.Envelope{}, fmt.Errorf("invalid ancestor")
			}
			return blocks[i], nil
		})
		if err != nil {
			return fail("%v", err)
		}
		row.Finalized = cp.Height
		a.finalAt = append(a.finalAt, poa.Finality{Finalized: cp})
		a.rows = append(a.rows, row)

	}
	a.Head = uint64(len(blocks) - 1)
	last := a.finalAt[len(a.finalAt)-1]
	a.Finalized, a.FinalH, a.FinalID = last.Finalized, last.Finalized.Height, hex.EncodeToString(last.Finalized.ID)
	return a, nil
}

// Restart audit: the finality committed by the block at the pre-restart head
// stays canonical, and blocks stamped after restartAfter carry signatures
// that finalize beyond it.
type restartAudit struct {
	PreHead       uint64   `json:"preRestartHead"`
	PreHeadID     string   `json:"preRestartHeadId"`
	PreFinalized  uint64   `json:"preRestartFinalized"`
	PreFinalID    string   `json:"preRestartFinalizedId"`
	PostFinalized uint64   `json:"postRestartFinalized"`
	PostFinalID   string   `json:"postRestartFinalizedId"`
	Gap           []uint64 `json:"placeholderRunAfterRestart"` // heights of the outage's placeholder blocks
	SameOnMembers []string `json:"preFinalizedCanonicalOn"`
}

func auditRestart(a *chainAudit, ids []core.ID, blocks []composed.Envelope, pre uint64, after int64) (restartAudit, error) {
	r := restartAudit{PreHead: pre, PreHeadID: hex.EncodeToString([]byte(ids[pre]))}
	pf := a.finalAt[pre].Finalized
	r.PreFinalized, r.PreFinalID = pf.Height, hex.EncodeToString(pf.ID)
	last := a.finalAt[len(a.finalAt)-1].Finalized
	r.PostFinalized, r.PostFinalID = last.Height, hex.EncodeToString(last.ID)
	if !bytes.Equal([]byte(ids[pf.Height]), pf.ID) {
		return r, fmt.Errorf("pre-restart finalized block %d replaced", pf.Height)
	}
	for h := pre + 1; h < uint64(len(blocks)); h++ {
		b := blocks[h]
		if b.Header.Timestamp <= after {
			if composed.IsPlaceholder(b) {
				r.Gap = append(r.Gap, h)
			}
			continue
		}
	}
	if r.PostFinalized <= r.PreFinalized {
		return r, fmt.Errorf("finality did not advance after the restart: %d -> %d", r.PreFinalized, r.PostFinalized)
	}
	return r, nil
}

// Vote audit.

type voteAudit struct {
	Tx           string `json:"tx"`
	SourceShard  uint64 `json:"sourceShard"`
	SourceBlock  uint64 `json:"sourceBlock"`
	SourceDebit  string `json:"sourceDebit"` // voter balance before − after the source block
	Message      string `json:"message"`
	Voter        string `json:"voter"`
	Candidate    string `json:"candidate"`
	Amount       string `json:"amount"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	CreditBlock  uint64 `json:"creditBlock"`
	SharesDelta  string `json:"voterSharesDelta"`
	BalanceDelta string `json:"voterBalanceDelta"`
	VaultDelta   string `json:"vaultDelta"`
}

func amountDelta(after, before assetcap.Amount) string {
	if d, e := after.Sub(before); e == nil {
		return d.String()
	}
	d, _ := before.Sub(after)
	return "-" + d.String()
}

// auditVotes finds registration and delegation messages on one directed edge.
func auditVotes(ctx context.Context, src, dst *auditDB, srcShard, dstShard uint64, platform [32]byte) ([]voteAudit, error) {
	var out []voteAudit
	for h := 1; h < len(src.ids); h++ {
		rs, e := src.receipts(uint64(h))
		if e != nil {
			return nil, e
		}
		for _, r := range rs {
			ms, e := account.ReceiptMessages(r.Data, platform)
			if e != nil {
				return nil, e
			}
			if len(ms) != 1 || ms[0].Dst != dstShard {
				continue
			}
			m := ms[0]
			method, args, e := system.Receiver(m)
			if e != nil || (method != system.ReceiveStake && method != system.ReceiveCandidate) {
				continue
			}
			p, _, e := system.DecodeStake(method, args)
			if e != nil {
				return nil, e
			}
			va := voteAudit{Tx: hex.EncodeToString([]byte(r.TransactionID)), SourceShard: srcShard, SourceBlock: uint64(h), Voter: hex.EncodeToString(p.From[:]),
				Candidate: hex.EncodeToString(p.To[:]), Amount: p.Amount.String()}
			id := m.ID()
			va.Message = hex.EncodeToString(id[:])
			before, e := src.state(uint64(h - 1))
			if e != nil {
				return nil, e
			}
			after, e := src.state(uint64(h))
			if e != nil {
				return nil, e
			}
			b0, _ := account.Balance(ctx, before, p.From)
			b1, _ := account.Balance(ctx, after, p.From)
			va.SourceDebit = amountDelta(b0, b1)
			// The target: the first canonical block whose state records it.
			head, e := dst.state(uint64(len(dst.ids) - 1))
			if e != nil {
				return nil, e
			}
			res, found, e := system.ReadStakeResult(ctx, head, id)
			if e != nil || !found {
				return nil, fmt.Errorf("vote %s not recorded on the target: %v", va.Message[:16], e)
			}
			if res.Origin != srcShard || res.Candidate != p.To || res.Voter != p.From || res.Amount != p.Amount {
				return nil, fmt.Errorf("election deposit %s does not match target result", va.Message[:16])
			}
			va.Status, va.Reason = res.Status, res.Reason
			hc := sort(len(dst.ids), func(i int) bool {
				s, e := dst.state(uint64(i))
				if e != nil {
					return false
				}
				_, ok, _ := system.ReadStakeResult(ctx, s, id)
				return ok
			})
			va.CreditBlock = uint64(hc)
			pre, e := dst.state(uint64(hc - 1))
			if e != nil {
				return nil, e
			}
			post, e := dst.state(uint64(hc))
			if e != nil {
				return nil, e
			}
			h0, _ := system.ReadHolding(ctx, pre, p.To, p.From)
			h1, _ := system.ReadHolding(ctx, post, p.To, p.From)
			va.SharesDelta = amountDelta(h1.Active.Units(), h0.Active.Units())
			x0, _ := account.Balance(ctx, pre, p.From)
			x1, _ := account.Balance(ctx, post, p.From)
			va.BalanceDelta = amountDelta(x1, x0)
			v0, _ := system.ReadVault(ctx, pre, p.To)
			v1, _ := system.ReadVault(ctx, post, p.To)
			va.VaultDelta = amountDelta(v1.Balance, v0.Balance)
			out = append(out, va)
		}
	}
	return out, nil
}

// sort returns the least i in [0, n) with ok(i), or n (binary search).
func sort(n int, ok func(int) bool) int {
	lo, hi := 0, n
	for lo < hi {
		m := (lo + hi) / 2
		if ok(m) {
			hi = m
		} else {
			lo = m + 1
		}
	}
	return lo
}

// Negative cases: altered copies must fail the same checks.
func auditNegatives(ctx context.Context, genesis []valcap.Member, ids []core.ID, blocks []composed.Envelope, pre uint64, after int64) map[string]string {
	out := map[string]string{}
	clone := func() []composed.Envelope {
		c := make([]composed.Envelope, len(blocks))
		copy(c, blocks)
		return c
	}
	// 1. A normal block of an elected set loses its seal.
	for h := len(blocks) - 1; h > 0; h-- {
		if !composed.IsPlaceholder(blocks[h]) {
			bs := clone()
			bs[h].Proof = nil
			_, e := auditChain(ctx, genesis, ids, bs)
			out["seal removed at "+fmt.Sprint(h)] = errString(e)
			bs = clone()
			bs[h].Proof = bytes.Clone(blocks[h].Proof)
			bs[h].Proof[0] ^= 1
			_, e = auditChain(ctx, genesis, ids, bs)
			out["seal altered at "+fmt.Sprint(h)] = errString(e)
			break
		}
	}
	// A taller head alone does not demonstrate confirmation progress.
	if a, e := auditChain(ctx, genesis, ids, blocks); e == nil {
		hollow := *a
		hollow.finalAt = slices.Clone(a.finalAt)
		bs := clone()
		for h := pre + 1; h < uint64(len(bs)); h++ {
			hollow.finalAt[h] = poa.Finality{Justified: a.finalAt[pre].Justified, Finalized: a.finalAt[pre].Finalized}

		}
		_, e := auditRestart(&hollow, ids, bs, pre, after)
		out[fmt.Sprintf("head grows %d -> %d, finality stays %d", pre, len(bs)-1, a.finalAt[pre].Finalized.Height)] = errString(e)
		// 4. The pre-restart finalized block is replaced on the later chain.
		ids2 := slices.Clone(ids)
		f := a.finalAt[pre].Finalized.Height
		ids2[f] = core.ID(strings.Repeat("\x00", 32))
		_, e = auditRestart(a, ids2, blocks, pre, after)
		out[fmt.Sprintf("finalized block %d replaced after restart", f)] = errString(e)
	}
	return out
}

func errString(e error) string {
	if e == nil {
		return "ACCEPTED"
	}
	return "rejected: " + e.Error()
}

func auditMember(ctx context.Context, mf *shard.Manifest, s *shard.Shard, binding []byte, d *auditDB) (*chainAudit, error) {
	for i := range d.blocks {
		if !bytes.Equal(d.blocks[i].Header.Binding, binding) {
			return nil, fmt.Errorf("height %d: wrong shard binding", i)
		}
		ts, err := mf.SlotTime(s.Activation + uint64(i))
		if err != nil {
			return nil, err
		}
		d.blocks[i].Header.Timestamp = ts
	}
	a, err := auditChain(ctx, s.Validators(), d.ids, d.blocks)
	if err != nil || len(a.Sets) == 1 {
		return a, err
	}
	if mf.Election == nil {
		return nil, errors.New("unexpected validator change on static shard")
	}
	// Each announced set is the elected set of the term starting there.
	head, e := d.state(a.Head)
	if e != nil {
		return nil, e
	}
	for _, set := range a.Sets[1:] {
		term, ok, e := system.ReadTerm(ctx, head, set.From/mf.Election.TermSlots)
		if e != nil {
			return nil, e
		}
		members := make([]valcap.Member, len(term.Members))
		for i, r := range term.Members {
			members[i] = r.Member
		}
		if !ok || term.Start != set.From || term.Status != system.TermElected || shardcap.SetID(members) != core.ID(set.announced[:]) {
			return nil, fmt.Errorf("set at height %d does not match locked term", set.From)
		}
		set.Term = fmt.Sprintf("term %d locked at %d, epoch %d", term.Term, term.LockedAt, term.Epoch)
		for _, r := range term.Members {
			set.Keys = append(set.Keys, string(r.Member.ID)+":"+hex.EncodeToString(r.Member.Key.Bytes)[:12])
		}
	}
	return a, nil
}

func auditNode(ctx context.Context, mf *shard.Manifest, config string) (map[string]any, error) {
	file, err := os.Open(config)
	if err != nil {
		return nil, err
	}
	cfg, err := assembly.Decode(file)
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	report := map[string]any{"platform": shard.PlatformHex(mf), "config": config}
	bindings, err := shard.Bindings(mf)
	if err != nil {
		return nil, err
	}
	for i, sh := range mf.Shards {
		id := sh.ID
		name := shard.ShardPrefix(id) + "backend"
		if _, ok := cfg.Plugins[name]; !ok && len(mf.Shards) == 1 {
			name = "backend"
		}
		plugin, _ := cfg.Plugins[name].(map[string]any)
		params, _ := plugin["config"].(map[string]any)
		path, _ := params["path"].(string)
		if plugin["use"] != "storage/backend/bolt" || path == "" {
			return nil, fmt.Errorf("missing Bolt backend %s for shard %d", name, id)
		}
		d, err := openAuditDB(path, name)
		if err != nil {
			return nil, err
		}
		a, err := auditMember(ctx, mf, &sh, bindings[i].Binding, d)
		d.db.Close()
		if err != nil {
			return nil, fmt.Errorf("shard %d: %w", id, err)
		}
		report[fmt.Sprintf("shard%d", id)] = a
	}
	return report, nil
}

func runAudit(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("audit", flag.ContinueOnError)
	config := f.String("config", "", "node.yaml of a stopped full node")
	manifest := f.String("manifest", "", "platform manifest for --config")
	netDir := f.String("net", "", "network directory from init (platform.yaml, nodes/); members must be stopped")
	at := f.String("restart-head", "", "hex ID (or prefix) of shard 1's head before the restart")
	resumed := f.Uint64("restart-resumed", 0, "shard 1 head height first read after the restart: later blocks were built by the restarted members (required with --restart-head)")
	out := f.String("out", "", "report file (default stdout)")
	if e := f.Parse(args); e != nil {
		return e
	}
	if *config != "" {
		if *manifest == "" || *netDir != "" || *at != "" || *resumed != 0 {
			return errors.New("use --config with --manifest only, without network or restart options")
		}
		mf, err := shard.Load(*manifest)
		if err != nil {
			return err
		}
		report, err := auditNode(ctx, mf, *config)
		if err != nil {
			return err
		}
		return writeReport(*out, report)
	}
	if *netDir == "" || *manifest != "" {
		return errors.New("specify --net or --config with --manifest")
	}
	mf, e := shard.Load(filepath.Join(*netDir, "platform.yaml"))
	if e != nil {
		return e
	}
	report := map[string]any{"platform": hex.EncodeToString(func() []byte { p := mf.PlatformID(); return p[:] }())}
	dbs := map[uint64][]*auditDB{}
	var failures []string
	bindings, err := shard.Bindings(mf)
	if err != nil {
		return err
	}
	for index, s := range mf.Shards {
		sr := map[string]any{}
		var ref *auditDB
		var refAudit *chainAudit
		for _, m := range s.Members {
			d, e := openAuditDB(filepath.Join(*netDir, "nodes", m.ID, "chain.db"), m.ID)
			if e != nil {
				return e
			}
			defer d.db.Close()
			dbs[s.ID] = append(dbs[s.ID], d)
			a, e := auditMember(ctx, mf, &s, bindings[index].Binding, d)
			if e != nil {
				return fmt.Errorf("shard %d %s: %w", s.ID, m.ID, e)
			}
			row := map[string]any{"head": a.Head, "finalized": a.FinalH, "finalizedId": a.FinalID, "seals": a.Seals}
			sr[m.ID] = row
			if ref == nil || a.Head > refAudit.Head {
				ref, refAudit = d, a
			}
		}
		// Agreement up to the lowest finalized height.
		low := refAudit.FinalH
		for _, d := range dbs[s.ID] {
			if r, ok := sr[d.member].(map[string]any); ok {
				low = min(low, r["finalized"].(uint64))
			}
		}
		for _, d := range dbs[s.ID] {
			for h := uint64(0); h <= low && h < uint64(len(d.ids)); h++ {
				if d.ids[h] != ref.ids[h] {
					failures = append(failures, fmt.Sprintf("shard %d: %s and %s differ at finalized height %d", s.ID, d.member, ref.member, h))
					break
				}
			}
		}
		sr["agreedThroughFinalized"] = low
		sr["sets"] = refAudit.Sets
		sr["reference"] = ref.member
		// Boundary rows: around every set change.
		var rows []blockRow
		for i, set := range refAudit.Sets {
			if i == 0 {
				continue
			}
			for h := max(set.From, 4) - 3; h <= set.From+4 && h <= refAudit.Head; h++ {
				rows = append(rows, refAudit.rows[h-1])
			}
		}
		sr["boundaries"] = rows
		// Restart: the same slot on every shard as shard 1's restart head.
		if *at != "" {
			var pre uint64
			var preTS int64
			for h, id := range dbs[1][0].ids {
				if strings.HasPrefix(hex.EncodeToString([]byte(id)), *at) {
					pre, preTS = uint64(h), dbs[1][0].blocks[h].Header.Timestamp
				}
			}
			if preTS == 0 {
				for _, d := range dbs[1] {
					for h, id := range d.ids {
						if strings.HasPrefix(hex.EncodeToString([]byte(id)), *at) {
							pre, preTS = uint64(h), d.blocks[h].Header.Timestamp
						}
					}
				}
			}
			if *resumed <= pre || *resumed >= uint64(len(dbs[1][0].blocks)) {
				return fmt.Errorf("--restart-resumed must be a shard 1 height above the restart head")
			}
			// Slots are global: the same timestamp bounds every shard.
			after := dbs[1][0].blocks[*resumed].Header.Timestamp
			for h, b := range ref.blocks {
				if b.Header.Timestamp == preTS {
					pre = uint64(h)
				}
			}
			r, e := auditRestart(refAudit, ref.ids, ref.blocks, pre, after)
			for _, d := range dbs[s.ID] {
				if r.PreFinalized < uint64(len(d.ids)) && hex.EncodeToString([]byte(d.ids[r.PreFinalized])) == r.PreFinalID {
					r.SameOnMembers = append(r.SameOnMembers, d.member)
				}
			}
			if e != nil {
				failures = append(failures, fmt.Sprintf("shard %d restart: %v", s.ID, e))
			}
			if len(r.SameOnMembers) != len(dbs[s.ID]) {
				failures = append(failures, fmt.Sprintf("shard %d restart: pre-restart finalized block not canonical on every member", s.ID))
			}
			sr["restart"] = r
			sr["negatives"] = auditNegatives(ctx, s.Validators(), ref.ids, ref.blocks, pre, after)
			for k, v := range sr["negatives"].(map[string]string) {
				if v == "ACCEPTED" {
					failures = append(failures, fmt.Sprintf("shard %d negative case accepted: %s", s.ID, k))
				}
			}
		}
		report[fmt.Sprintf("shard%d", s.ID)] = sr
	}
	// Votes: every neighbor pair.
	var votes []voteAudit
	for _, s := range mf.Shards {
		for _, t := range mf.Shards {
			if !shardcap.Adjacent(s.ID, t.ID) {
				continue
			}
			src, dst := longest(dbs[s.ID]), longest(dbs[t.ID])
			vs, e := auditVotes(ctx, src, dst, s.ID, t.ID, mf.PlatformID())
			if e != nil {
				failures = append(failures, fmt.Sprintf("votes %d->%d: %v", s.ID, t.ID, e))
			}
			for _, v := range vs {
				// Each vote lands exactly once: shares or balance, never both.
				minted := v.Status == system.StakeMinted && v.SharesDelta != "0" && v.VaultDelta == v.Amount && v.BalanceDelta == "0"
				credited := v.Status == system.StakeCredited && v.SharesDelta == "0" && v.VaultDelta == "0" && v.BalanceDelta == v.Amount
				if !minted && !credited {
					failures = append(failures, fmt.Sprintf("vote %s: principal not attributed exactly once", v.Tx[:16]))
				}
			}
			votes = append(votes, vs...)
		}
	}
	report["votes"] = votes
	report["failures"] = failures
	if err := writeReport(*out, report); err != nil {
		return err
	}
	if len(failures) != 0 {
		return errors.New("audit failed:\n  " + strings.Join(failures, "\n  "))
	}
	return nil
}

func longest(ds []*auditDB) *auditDB {
	var out *auditDB
	for _, d := range ds {
		if out == nil || len(d.ids) > len(out.ids) {
			out = d
		}
	}
	return out
}

func writeReport(out string, report map[string]any) error {
	data, err := json.MarshalIndent(report, "", " ")
	if err != nil {
		return err
	}
	if out != "" {
		return os.WriteFile(out, data, 0644)
	}
	_, err = fmt.Println(string(data))
	return err
}
