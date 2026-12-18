package main

// Offline election audit (validator-election.md): reads the chain databases
// of stopped members, never a network, and checks from block bytes alone
//
//   - every canonical block's position: the member set its consensus field
//     names (genesis set, or the set announced at the first block of a new
//     set), the scheduled producer, and the producer's seal verified with
//     that set's key; empty blocks carry no producer or seal;
//   - every finality certificate against the set signing its block, the
//     justification/finality transition it implies, and that each finalized
//     checkpoint is the canonical block at its height;
//   - agreement of all members' canonical chains up to the lowest finalized
//     height;
//   - a restart checkpoint: the finality committed at a block before the
//     restart stays canonical on every member, and certificates signed by
//     the then-current set finalize later blocks stamped after the restart;
//   - cross-shard votes, one by one: the source receipt and envelope, the
//     target's recorded outcome, and the voter's shares or balance and the
//     vault before and after the crediting block.
//
// It also runs the same checks on altered copies (a seal removed, a
// certificate below quorum, headers that grow without finality) and
// requires each to fail.

import (
	"bytes"
	"context"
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

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/statetree"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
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
	db, e := bolt.Open(path, 0o400, &bolt.Options{ReadOnly: true})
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
			if e := json.Unmarshal(raw, &env); e != nil {
				return fmt.Errorf("block %x: %w", v[:4], e)
			}
			if env.ID() != core.ID(v) {
				return fmt.Errorf("block %x: stored under another ID", v[:4])
			}
			a.ids, a.blocks = append(a.ids, core.ID(v)), append(a.blocks, env)
			return nil
		})
	})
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
	ID      string   `json:"id"`
	Members []string `json:"members"`
	From    uint64   `json:"from"` // first height signed by this set
	Normal  int      `json:"normalBlocks"`
	Empty   int      `json:"emptyBlocks"`
	Certs   int      `json:"certificates"`
	// Term and Keys come from the term snapshot in state.
	// EmptyBy counts empty blocks by the member the schedule assigned.
	EmptyBy map[string]int `json:"emptyBy,omitempty"`
	Term    string         `json:"term,omitempty"`
	Keys    []string       `json:"keys,omitempty"`
}

type blockRow struct {
	Height    uint64 `json:"height"`
	ID        string `json:"id"`
	Set       string `json:"set"`
	Announce  bool   `json:"announce,omitempty"`
	Producer  string `json:"producer"`
	Empty     bool   `json:"empty,omitempty"`
	Seal      string `json:"seal"`
	Finalized uint64 `json:"finalized"`
	Cert      string `json:"certificate,omitempty"`
}

type chainAudit struct {
	Head      uint64         `json:"head"`
	Finalized poa.Checkpoint `json:"-"`
	FinalH    uint64         `json:"finalizedHeight"`
	FinalID   string         `json:"finalizedId"`
	Sets      []*setInfo     `json:"sets"`
	Seals     int            `json:"sealsVerified"`
	Certs     int            `json:"certificatesVerified"`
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
	f0, e := poa.HeaderFinality(blocks[0])
	if e != nil {
		return a, e
	}
	a.finalAt = []poa.Finality{f0}
	cur := 0
	for h := 1; h < len(blocks); h++ {
		b, parent := blocks[h], blocks[h-1]
		fail := func(f string, x ...any) (*chainAudit, error) {
			return a, fmt.Errorf("height %d: %s", h, fmt.Sprintf(f, x...))
		}
		if b.Header.Height != uint64(h) || !bytes.Equal(b.Header.Parent, []byte(ids[h-1])) {
			return fail("does not extend the canonical parent")
		}
		c, e := poa.DecodeConsensusV2(b.Header.Consensus)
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
			a.Sets = append(a.Sets, &setInfo{ID: shortID(c.MemberSet[:]), Members: memberIDs(c.Announce), From: uint64(h)})
			row.Announce = true
		} else if c.Announce != nil {
			return fail("announcement of the unchanged set")
		}
		ms, si := sets[cur], a.Sets[cur]
		a.setAt = append(a.setAt, cur)
		if c.Height != uint64(h) {
			return fail("consensus height %d", c.Height)
		}
		if composed.IsEmpty(b) {
			if len(b.Proof) != 0 {
				return fail("empty block carries a seal")
			}
			row.Empty, row.Seal, row.Producer = true, "none (empty)", "-"
			si.Empty++
			if si.EmptyBy == nil {
				si.EmptyBy = map[string]int{}
			}
			si.EmptyBy[string(ms[poa.Proposer(uint64(h), c.View, len(ms))].ID)]++
		} else {
			m := ms[poa.Proposer(uint64(h), c.View, len(ms))]
			row.Producer = string(b.Header.Producer)
			if string(b.Header.Producer) != string(m.ID) {
				return fail("producer %q, schedule names %q", b.Header.Producer, m.ID)
			}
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
		// Finality: derived from the parent plus an optional certificate,
		// which the set signing this block verifies.
		f, e := poa.HeaderFinality(b)
		if e != nil {
			return fail("%v", e)
		}
		pf := a.finalAt[h-1]
		want := poa.Finality{Justified: pf.Justified, Finalized: pf.Finalized}
		if cert := f.Certificate; cert != nil {
			if composed.IsEmpty(b) {
				return fail("empty block carries a certificate")
			}
			if cert.Target.Height != parent.Header.Height || !bytes.Equal(cert.Target.ID, []byte(ids[h-1])) ||
				cert.Source.Height != pf.Justified.Height || !bytes.Equal(cert.Source.ID, pf.Justified.ID) {
				return fail("certificate does not link the parent's justification to the parent")
			}
			if e := poa.VerifyCertificate(ctx, v, b.Header.Binding, ms, *cert); e != nil {
				return fail("%v", e)
			}
			want.Justified = cert.Target
			if fin, ok := cert.Finalizes(); ok {
				want.Finalized = fin
			}
			row.Cert = fmt.Sprintf("%d→%d by %d/%d of set %s", cert.Source.Height, cert.Target.Height, len(cert.Signatures), len(ms), si.ID[:8])
			si.Certs++
			a.Certs++
		}
		if f.Justified.Height != want.Justified.Height || !bytes.Equal(f.Justified.ID, want.Justified.ID) ||
			f.Finalized.Height != want.Finalized.Height || !bytes.Equal(f.Finalized.ID, want.Finalized.ID) {
			return fail("finality state does not follow from parent and certificate")
		}
		if f.Finalized.Height > uint64(h) || !bytes.Equal(f.Finalized.ID, []byte(ids[f.Finalized.Height])) {
			return fail("finalized checkpoint is not canonical")
		}
		row.Finalized = f.Finalized.Height
		a.finalAt = append(a.finalAt, f)
		a.rows = append(a.rows, row)
	}
	a.Head = uint64(len(blocks) - 1)
	last := a.finalAt[len(a.finalAt)-1]
	a.Finalized, a.FinalH, a.FinalID = last.Finalized, last.Finalized.Height, hex.EncodeToString(last.Finalized.ID)
	return a, nil
}

// Restart audit: the finality committed by the block at the pre-restart head
// stays canonical, and blocks stamped after restartAfter carry certificates
// that finalize beyond it.
type restartAudit struct {
	PreHead       uint64   `json:"preRestartHead"`
	PreHeadID     string   `json:"preRestartHeadId"`
	PreFinalized  uint64   `json:"preRestartFinalized"`
	PreFinalID    string   `json:"preRestartFinalizedId"`
	PostFinalized uint64   `json:"postRestartFinalized"`
	PostFinalID   string   `json:"postRestartFinalizedId"`
	Gap           []uint64 `json:"emptyRunAfterRestart"` // heights of the outage's empty blocks
	PostCerts     int      `json:"certificatesAfterRestart"`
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
			if composed.IsEmpty(b) {
				r.Gap = append(r.Gap, h)
			}
			continue
		}
		if f, _ := poa.HeaderFinality(b); f.Certificate != nil {
			r.PostCerts++
		}
	}
	if r.PostFinalized <= r.PreFinalized || r.PostCerts == 0 {
		return r, fmt.Errorf("finality did not advance after the restart: %d -> %d with %d certificates", r.PreFinalized, r.PostFinalized, r.PostCerts)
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

// auditVotes finds every KindStake and KindCandidate envelope sent by src and
// follows it on dst. A registration's voter and candidate are its sender.
func auditVotes(ctx context.Context, src, dst *auditDB, srcShard uint64) ([]voteAudit, error) {
	var out []voteAudit
	for h := 1; h < len(src.ids); h++ {
		rs, e := src.receipts(uint64(h))
		if e != nil {
			return nil, e
		}
		for _, r := range rs {
			m, ok, e := account.ReceiptEnvelope(r.Data)
			if e != nil || !ok || m.Kind != shardcap.KindStake && m.Kind != shardcap.KindCandidate {
				continue
			}
			var p shardcap.Transfer
			if m.Kind == shardcap.KindStake {
				p, e = shardcap.DecodeTransfer(m.Payload)
			} else {
				var reg shardcap.Registration
				reg, e = shardcap.DecodeRegistration(m.Payload)
				p = shardcap.Transfer{From: reg.From, To: reg.From, Amount: reg.Amount}
			}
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
			res, found, e := account.ReadStakeResult(ctx, head, id)
			if e != nil || !found {
				return nil, fmt.Errorf("vote %s not recorded on the target: %v", va.Message[:16], e)
			}
			va.Status, va.Reason = res.Status, res.Reason
			hc := sort(len(dst.ids), func(i int) bool {
				s, e := dst.state(uint64(i))
				if e != nil {
					return false
				}
				_, ok, _ := account.ReadStakeResult(ctx, s, id)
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
			h0, _ := account.ReadHolding(ctx, pre, p.To, p.From)
			h1, _ := account.ReadHolding(ctx, post, p.To, p.From)
			va.SharesDelta = amountDelta(h1.Active.Units(), h0.Active.Units())
			x0, _ := account.Balance(ctx, pre, p.From)
			x1, _ := account.Balance(ctx, post, p.From)
			va.BalanceDelta = amountDelta(x1, x0)
			v0, _ := account.ReadVault(ctx, pre, p.To)
			v1, _ := account.ReadVault(ctx, post, p.To)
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
		if !composed.IsEmpty(blocks[h]) {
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
	// 2. The last certificate loses signatures until below quorum.
	for h := len(blocks) - 1; h > 0; h-- {
		f, _ := poa.HeaderFinality(blocks[h])
		if f.Certificate == nil {
			continue
		}
		c := *f.Certificate
		n := len(c.Signatures)
		// Drop the last signers until one below quorum.
		bits := bytes.Clone(c.Signers)
		sigs := slices.Clone(c.Signatures)
		q := poa.Quorum(len(membersAt(ctx, genesis, blocks[:h+1])))
		for i := len(bits)*8 - 1; i >= 0 && len(sigs) >= q; i-- {
			if bits[i/8]&(0x80>>(i%8)) != 0 {
				bits[i/8] &^= 0x80 >> (i % 8)
				sigs = sigs[:len(sigs)-1]
			}
		}
		c.Signers, c.Signatures = bits, sigs
		e := poa.VerifyCertificate(ctx, gcked.Verifier{}, blocks[h].Header.Binding, membersAt(ctx, genesis, blocks[:h+1]), c)
		out[fmt.Sprintf("certificate at %d with %d of %d signatures", h, len(sigs), n)] = errString(e)
		break
	}
	// 3. Only the head grows: the blocks after the restart keep their seals
	// and heights but commit no new finality (each repeats the restart head's
	// state, no certificate). The restart check must refuse.
	if a, e := auditChain(ctx, genesis, ids, blocks); e == nil {
		hollow := *a
		hollow.finalAt = slices.Clone(a.finalAt)
		bs := clone()
		for h := pre + 1; h < uint64(len(bs)); h++ {
			hollow.finalAt[h] = poa.Finality{Justified: a.finalAt[pre].Justified, Finalized: a.finalAt[pre].Finalized}
			raw, _ := json.Marshal(hollow.finalAt[h])
			bs[h].Header.Finality = raw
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

// membersAt returns the set signing the last block of blocks.
func membersAt(ctx context.Context, genesis []valcap.Member, blocks []composed.Envelope) []valcap.Member {
	ms := genesis
	for _, b := range blocks[1:] {
		if c, e := poa.DecodeConsensusV2(b.Header.Consensus); e == nil && c.Announce != nil {
			ms = c.Announce
		}
	}
	return ms
}

func runAudit(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("audit", flag.ContinueOnError)
	netDir := f.String("net", "", "network directory from init (platform.yaml, nodes/); members must be stopped")
	at := f.String("restart-head", "", "hex ID (or prefix) of shard 1's head before the restart")
	resumed := f.Uint64("restart-resumed", 0, "shard 1 head height first read after the restart: later blocks were built by the restarted members (required with --restart-head)")
	out := f.String("out", "", "report file (default stdout)")
	if e := f.Parse(args); e != nil {
		return e
	}
	mf, e := shard.Load(filepath.Join(*netDir, "platform.yaml"))
	if e != nil {
		return e
	}
	report := map[string]any{"platform": hex.EncodeToString(func() []byte { p := mf.PlatformID(); return p[:] }())}
	dbs := map[uint64][]*auditDB{}
	var failures []string
	for _, s := range mf.Shards {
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
			a, e := auditChain(ctx, s.Validators(), d.ids, d.blocks)
			row := map[string]any{"head": a.Head, "finalized": a.FinalH, "finalizedId": a.FinalID, "seals": a.Seals, "certificates": a.Certs}
			if e != nil {
				row["error"] = e.Error()
				failures = append(failures, fmt.Sprintf("shard %d %s: %v", s.ID, m.ID, e))
			}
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
		// Each announced set is the elected set of the term starting there.
		if head, e := ref.state(uint64(len(ref.ids) - 1)); e == nil {
			for _, set := range refAudit.Sets[1:] {
				term, ok, e := account.ReadTerm(ctx, head, set.From/mf.Election.TermSlots)
				var got []string
				for _, r := range term.Members {
					got = append(got, string(r.Member.ID))
				}
				if e != nil || !ok || term.Start != set.From || term.Status != account.TermElected || !slices.Equal(got, set.Members) {
					failures = append(failures, fmt.Sprintf("shard %d: set from %d %v is not the locked term %+v", s.ID, set.From, set.Members, got))
				}
				set.Term = fmt.Sprintf("term %d locked at %d, epoch %d", term.Term, term.LockedAt, term.Epoch)
				for _, r := range term.Members {
					set.Keys = append(set.Keys, string(r.Member.ID)+":"+hex.EncodeToString(r.Member.Key.Bytes)[:12])
				}

			}
		}
		sr["sets"] = refAudit.Sets
		sr["reference"] = ref.member
		// Boundary rows: around every set change.
		var rows []blockRow
		for i, set := range refAudit.Sets {
			if i == 0 {
				continue
			}
			for h := set.From - 3; h <= set.From+4 && h <= refAudit.Head; h++ {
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
			vs, e := auditVotes(ctx, src, dst, s.ID)
			if e != nil {
				failures = append(failures, fmt.Sprintf("votes %d->%d: %v", s.ID, t.ID, e))
			}
			for _, v := range vs {
				// Each vote lands exactly once: shares or balance, never both.
				minted := (v.Status == account.StakeMinted || v.Status == account.StakeRegistered) && v.SharesDelta != "0" && v.VaultDelta == v.Amount && v.BalanceDelta == "0"
				credited := v.Status == account.StakeCredited && v.SharesDelta == "0" && v.VaultDelta == "0" && v.BalanceDelta == v.Amount
				if !minted && !credited {
					failures = append(failures, fmt.Sprintf("vote %s: principal not attributed exactly once", v.Tx[:16]))
				}
			}
			votes = append(votes, vs...)
		}
	}
	report["votes"] = votes
	report["failures"] = failures
	data, _ := json.MarshalIndent(report, "", " ")
	if *out != "" {
		if e := os.WriteFile(*out, data, 0o644); e != nil {
			return e
		}
	} else {
		fmt.Println(string(data))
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
