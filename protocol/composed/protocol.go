package composed

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/capability"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/internal/scheme"

	"math"
	"math/big"
	"sort"
	"time"
)

type Config struct {
	Network       string
	ReferenceBody bool
	// StateCommitment selects "flat/v1" (default) or "state-tree/v1". A
	// non-default scheme is appended to the genesis binding, so it changes the
	// protocol descriptor and genesis of the chain.
	StateCommitment string
	GenesisTime     int64
	Producer        []byte
	Clock           func() time.Time
	// Shard enables the neighbor-reference protocol (docs/sharding/protocol.md
	// D3): its binding enters the genesis binding, headers carry neighbor
	// references. The shard header version selects the output format.
	Shard *shardcap.Layout
	// References resolves neighbor references above height K (S3); without
	// it such blocks can be neither drafted nor validated.
	References shardcap.ReferenceSource
	// Topology, when set, replaces Shard's activation table per slot with
	// the node's adopted one and holds back slots beyond its horizon.
	Topology shardcap.Topology
}
type Protocol struct {
	decisions  chaincap.DecisionVerifier
	inputs     inboundCache
	outputs    outputCache
	cfg        Config
	engine     model.Engine
	economics  Economics
	currency   assetcap.Currency
	rule       Rule
	choice     Choice
	descriptor core.ProtocolDescriptor
	binding    []byte
	scheme     scheme.Scheme
	genesis    Envelope
	state      map[string][]byte
}
type block struct {
	value Envelope
	id    core.ID
}

func (b *block) ID() core.ID { return b.id }
func DoubleHash(data []byte) []byte {
	a := sha256.Sum256(data)
	b := sha256.Sum256(a[:])
	return bytes.Clone(b[:])
}
func (e Envelope) ID() core.ID {
	data, err := wirecodec.Marshal(e.Header)
	if err != nil {
		return ""
	}
	return core.ID(string(DoubleHash(append([]byte("gochainkit/composed/block/v1\x00"), data...))))
}
func clone(e Envelope) Envelope {
	e.Header.Binding = bytes.Clone(e.Header.Binding)
	e.Header.Parent = bytes.Clone(e.Header.Parent)
	e.Header.TransactionsRoot = bytes.Clone(e.Header.TransactionsRoot)
	e.Header.StateRoot = bytes.Clone(e.Header.StateRoot)
	e.Header.ReceiptsRoot = bytes.Clone(e.Header.ReceiptsRoot)
	e.Header.Producer = bytes.Clone(e.Header.Producer)
	e.Header.Consensus = bytes.Clone(e.Header.Consensus)
	e.Header.Finality = bytes.Clone(e.Header.Finality)

	e.Header.Timeout = bytes.Clone(e.Header.Timeout)

	e.Proof = bytes.Clone(e.Proof)
	if e.Transactions != nil {
		txs := make([][]byte, len(e.Transactions))
		for i, tx := range e.Transactions {
			txs[i] = bytes.Clone(tx)
		}
		e.Transactions = txs
	}
	if e.References != nil {
		refs := make([][]byte, len(e.References))
		for i, v := range e.References {
			refs[i] = bytes.Clone(v)
		}
		e.References = refs
	}
	return e
}

func Wrap(e Envelope) (core.Block, error) {
	if !e.Header.ValidFormat() || len(e.Header.Binding) != 32 {
		return nil, fmt.Errorf("invalid composed envelope")
	}
	e = clone(e)
	id := e.ID()
	if id == "" {
		return nil, fmt.Errorf("malformed header")
	}
	return &block{e, id}, nil
}
func Unwrap(b core.Block) (Envelope, error) {
	v, ok := b.(*block)
	if !ok || v == nil {
		return Envelope{}, fmt.Errorf("not a composed block")
	}
	return clone(v.value), nil
}
func New(c Config, engine model.Engine, rule Rule, choice Choice) (*Protocol, error) {
	if c.Network == "" || c.GenesisTime <= 0 || capability.IsNil(engine) || capability.IsNil(rule) || capability.IsNil(choice) || rule.ID() == "" || choice.ID() == "" {
		return nil, fmt.Errorf("composed configuration required")
	}
	if engine.Protocol().Network != c.Network {
		return nil, fmt.Errorf("model network mismatch")
	}
	if e := engine.Protocol().Validate(); e != nil {
		return nil, e
	}
	if required, ok := engine.(model.ContextRequirement); ok && required.RequiresExecutionContext() {
		if _, ok := engine.(model.ContextualEngine); !ok {
			return nil, fmt.Errorf("model requires execution context but lacks ExecuteInContext")
		}
	}
	var economics Economics
	var currency assetcap.Currency
	if candidate, ok := rule.(Economics); ok && candidate.Enabled() {
		economics = candidate
		var compatible bool
		currency, compatible = engine.(assetcap.Currency)
		if !compatible {
			return nil, fmt.Errorf("economic rules require currency capability")
		}
	}
	state, e := engine.Genesis(context.Background())
	if e != nil {
		return nil, e
	}
	state, e = core.ApplyStateChanges(context.Background(), state, nil, nil)
	if e != nil {
		return nil, e
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.Shard != nil {
		if _, ok := rule.(SlotClock); !ok {
			return nil, fmt.Errorf("shard rule needs a slot clock")
		}
		layout := c.Shard.Freeze()
		if c.ReferenceBody {
			return nil, fmt.Errorf("shard blocks require full transactions")
		}
		if e = layout.Validate(); e != nil {
			return nil, e
		}
		c.Shard = layout
	}
	c.Producer = bytes.Clone(c.Producer)
	sc, e := scheme.Parse(c.StateCommitment)
	if e != nil {
		return nil, e
	}
	var root []byte
	if sc == scheme.Tree {
		tree, e := scheme.TreeRoot(context.Background(), nil, state, nil)
		if e != nil {
			return nil, e
		}
		root = tree[:]
	} else {
		root = stateHash(state)
	}
	bindingData, e := wirecodec.Marshal(struct {
		Network      string
		GenesisTime  int64
		Model        core.ProtocolDescriptor
		State        []byte
		Rule, Choice string
	}{c.Network, c.GenesisTime, engine.Protocol(), root, rule.ID(), choice.ID()})
	if e != nil {
		return nil, e
	}
	if c.ReferenceBody {
		bindingData = append(bindingData, []byte("/reference-body/v1")...)
	}
	if sc == scheme.Tree {
		bindingData = append(bindingData, []byte("/"+scheme.TreeName)...)
	}
	if c.Shard != nil {
		bindingData = append(append(bindingData, '/'), c.Shard.Binding()...)
	}
	binding := DoubleHash(bindingData)
	// Models that sign under the chain identity learn it here:
	// the binding commits to their genesis, so it cannot be a constructor input.
	if b, ok := engine.(model.ChainBinder); ok {
		if e = b.BindChain(core.ID(string(binding))); e != nil {
			return nil, e
		}
	}
	p := &Protocol{cfg: c, engine: engine, economics: economics, currency: currency, rule: rule, choice: choice, binding: binding, scheme: sc, state: state, descriptor: core.ProtocolDescriptor{Name: "composed", Version: "1/" + hex.EncodeToString(binding), Network: c.Network}}
	if dc, ok := choice.(DecisionChoice); ok {
		if c.Shard == nil {
			return nil, fmt.Errorf("decision choice requires a shard layout")
		}
		if c.Topology != nil {
			source, ok := choice.(interface{ SupportsDynamicReferences() bool })
			if !ok || !source.SupportsDynamicReferences() || capability.IsNil(c.References) {
				return nil, fmt.Errorf("dynamic decisions require installed references")
			}
			if _, ok := c.References.(ParentHeaderSource); !ok {
				return nil, fmt.Errorf("dynamic decisions require parent headers")
			}
		}
		p.decisions, e = dc.BindDecisions(p, rule, c.Shard.Clone(), core.ID(binding))
		if e != nil {
			return nil, e
		}
		if capability.IsNil(p.decisions) {
			return nil, fmt.Errorf("missing decision verifier")
		}
	}
	p.genesis = Envelope{Header: Header{Type: GenericBlockType, Version: GenericHeaderVersion, Binding: bytes.Clone(binding), Timestamp: c.GenesisTime, StateRoot: root, TransactionsRoot: transactionRoot(nil), ReceiptsRoot: receiptRoot(nil)}}
	if c.Shard != nil {
		p.genesis.Header.Type = ShardBlockType
		p.genesis.Header.Version = ShardHeaderVersion
	}
	// Genesis sends nothing but commits an empty list on each live edge.
	if p.genesis.Header.NeighborRefs, e = p.draftLinks(context.Background(), nil, 0); e != nil {
		return nil, e
	}
	if e = p.finalizeLinks(&p.genesis.Header, nil); e != nil {
		return nil, e
	}
	if header, ok := rule.(HeaderRule); ok {
		p.genesis.Header.Consensus, e = header.Genesis(p.genesis.Header)
		if e != nil {
			return nil, e
		}
	}
	return p, nil
}
func (p *Protocol) Protocol() core.ProtocolDescriptor { return p.descriptor }
func (p *Protocol) BlockHeight(b core.Block) (uint64, error) {
	v, err := Unwrap(b)
	return v.Header.Height, err
}
func (p *Protocol) PolicyID() string { return p.choice.ID() }
func (p *Protocol) EncodeTransaction(t core.Transaction) ([]byte, error) {
	return p.engine.EncodeTransaction(t)
}
func (p *Protocol) DecodeTransaction(v []byte) (core.Transaction, error) {
	return p.engine.DecodeTransaction(bytes.Clone(v))
}
func (p *Protocol) ValidateTransaction(ctx context.Context, t core.Transaction) error {
	return p.engine.ValidateTransaction(ctx, t)
}
func (p *Protocol) EncodeBlock(b core.Block) ([]byte, error) {
	e, err := Unwrap(b)
	if err != nil {
		return nil, err
	}
	if p.cfg.ReferenceBody {
		e.Transactions = nil
	}
	return wirecodec.Marshal(e)
}
func (p *Protocol) DecodeBlock(raw []byte) (core.Block, error) {
	if len(raw) > 4<<20 {
		return nil, core.ErrFull
	}
	var e Envelope
	if err := wirecodec.Unmarshal(raw, &e); err != nil {
		return nil, err
	}
	if err := p.restoreShard(&e.Header); err != nil {
		return nil, err
	}
	if !bytes.Equal(e.Header.Binding, p.binding) {
		return nil, fmt.Errorf("foreign chain binding")
	}
	if p.cfg.ReferenceBody && e.Transactions != nil || !p.cfg.ReferenceBody && len(e.References) != 0 {
		return nil, fmt.Errorf("unexpected body format")
	}
	return Wrap(e)
}
func (p *Protocol) Transactions(b core.Block) ([]core.Transaction, error) {
	e, err := Unwrap(b)
	if err != nil {
		return nil, err
	}
	if p.cfg.ReferenceBody && len(e.Transactions) != len(e.References) {
		return nil, fmt.Errorf("reference body unavailable")
	}
	out := make([]core.Transaction, len(e.Transactions))
	for i, data := range e.Transactions {
		out[i], err = p.engine.DecodeTransaction(bytes.Clone(data))
		if err != nil {
			return nil, err
		}
	}
	if p.cfg.ReferenceBody {
		if _, err = p.Attach(b, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}
func (p *Protocol) Genesis(ctx context.Context) (core.Block, map[string][]byte, error) {
	state, e := core.ApplyStateChanges(ctx, p.state, nil, nil)
	if e != nil {
		return nil, nil, e
	}
	b, e := Wrap(p.genesis)
	return b, state, e
}
func (p *Protocol) Parent(b core.Block) (core.ID, error) {
	e, err := Unwrap(b)
	return core.ID(string(e.Header.Parent)), err
}
func (p *Protocol) draftConsensus(ctx context.Context, parent Envelope, h Header) ([]byte, error) {
	if rule, ok := p.rule.(HeaderRule); ok {
		return rule.Draft(ctx, parent, h)
	}
	return nil, nil
}

func (p *Protocol) Draft(ctx context.Context, parent core.Block, txs []core.Transaction) (core.Block, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	old, b, e := p.nextBlock(parent)
	if e != nil {
		return nil, e
	}
	p.localPosition(old.Header, &b.Header)
	if v, ok := p.rule.(ViewRule); ok {
		if e = v.Position(ctx, old, &b.Header); e != nil {
			return nil, e
		}
		if len(b.Header.Timeout) != 0 {
			txs = nil // fill blocks carry no user transactions (consensus.md §3.4)
		}
	}
	for _, t := range txs {
		if e := p.engine.ValidateTransaction(ctx, t); e != nil {
			return nil, e
		}
		raw, e := p.engine.EncodeTransaction(t)
		if e != nil {
			return nil, e
		}
		b.Transactions = append(b.Transactions, bytes.Clone(raw))
		if p.cfg.ReferenceBody {
			b.References = append(b.References, []byte(t.ID()))
		}
	}
	if e = p.draftBody(ctx, &old.Header, &b); e != nil {
		return nil, e
	}
	if f, ok := p.choice.(FinalityChoice); ok && p.genesis.Header.Type != ShardBlockType {
		if b.Header.Finality, e = f.Certificate(ctx, old); e != nil {
			return nil, e
		}
	}
	b.Header.Consensus, e = p.draftConsensus(ctx, old, b.Header)
	if e != nil {
		return nil, e
	}
	return Wrap(b)
}
func (p *Protocol) Finalize(ctx context.Context, d core.Block, r core.ExecutionResult) (core.Block, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	b, e := Unwrap(d)
	if e != nil {
		return nil, e
	}
	if r.BlockID != d.ID() || r.Parent != core.ID(string(b.Header.Parent)) || len(r.StateRoot) != 32 {
		return nil, fmt.Errorf("execution binding mismatch")
	}
	b.Header.StateRoot = []byte(r.StateRoot)
	b.Header.ReceiptsRoot = receiptRoot(r.Receipts)

	if e = p.finalizeLinks(&b.Header, r.Receipts); e != nil {
		return nil, e
	}
	return Wrap(b)
}

// historyKey carries the ledger view a validation runs against.
type historyKey struct{}

// WithHistory records the ledger view a validation runs against, so rules
// whose inputs live in chain state (governed membership) read the same view,
// also while the store is still opening.
func WithHistory(ctx context.Context, h core.ChainStore) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, historyKey{}, h)
}

// History returns the view recorded by WithHistory, nil without one.
func History(ctx context.Context) core.ChainStore {
	h, _ := ctx.Value(historyKey{}).(core.ChainStore)
	return h
}

func (p *Protocol) ValidateCandidate(ctx context.Context, history core.ChainStore, parent, b core.Block) error {
	ctx = WithHistory(ctx, history)
	if e := p.common(ctx, history, parent, b); e != nil {
		return e
	}
	if rule, ok := p.rule.(CandidateRule); ok {
		old, _ := Unwrap(parent)
		next, _ := Unwrap(b)
		return rule.ValidateCandidate(ctx, history, old, next)
	}
	return nil
}

// ValidateSeal implements cap/consensus.SealValidator using header fields only,
// so reference-body blocks need not be materialized first.
func (p *Protocol) ValidateSeal(ctx context.Context, history core.ChainStore, parent, b core.Block) error {
	ctx = WithHistory(ctx, history)
	if e := ctx.Err(); e != nil {
		return e
	}
	old, e := Unwrap(parent)
	if e != nil {
		return e
	}
	v, e := Unwrap(b)
	if e != nil {
		return e
	}
	if old.Header.Height == math.MaxUint64 || v.Header.Height != old.Header.Height+1 || core.ID(string(v.Header.Parent)) != parent.ID() {
		return core.ErrConflict
	}
	if v.Header.Type != p.genesis.Header.Type || v.Header.Version != p.genesis.Header.Version || !bytes.Equal(v.Header.Binding, p.binding) || !bytes.Equal(old.Header.Binding, p.binding) {
		return fmt.Errorf("invalid composed header")
	}
	if e = p.validateFinality(ctx, old, v); e != nil {
		return e
	}
	if e = p.validateRuleHeader(v.Header); e != nil {
		return e
	}
	if e = p.checkReferences(ctx, v.Header); e != nil {
		return e
	}
	if e = p.validateLinks(ctx, history, old.Header, v.Header); e != nil {
		return e
	}
	return p.rule.Validate(ctx, history, old, v, true)
}
func (p *Protocol) validateRuleHeader(h Header) error {
	if _, ok := p.rule.(HeaderRule); !ok && len(h.Consensus) != 0 {
		return fmt.Errorf("unexpected consensus field")
	}
	return p.validateView(h)
}

func (p *Protocol) common(ctx context.Context, history core.ChainStore, parent, b core.Block) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	old, e := Unwrap(parent)
	if e != nil {
		return e
	}
	v, e := Unwrap(b)
	if e != nil {
		return e
	}
	if old.Header.Height == math.MaxUint64 || v.Header.Height != old.Header.Height+1 || core.ID(string(v.Header.Parent)) != parent.ID() {
		return core.ErrConflict
	}
	if v.Header.Type != p.genesis.Header.Type || v.Header.Version != p.genesis.Header.Version || !bytes.Equal(v.Header.Binding, p.binding) || !bytes.Equal(old.Header.Binding, p.binding) || !bytes.Equal(p.bodyRoot(v), v.Header.TransactionsRoot) {
		return fmt.Errorf("invalid composed header")
	}
	if e = p.validateFinality(ctx, old, v); e != nil {
		return e
	}
	if e = p.validateRuleHeader(v.Header); e != nil {
		return e
	}
	if e = p.checkReferences(ctx, v.Header); e != nil {
		return e
	}
	if e = p.validateLinks(ctx, history, old.Header, v.Header); e != nil {
		return e
	}
	txs, e := p.Transactions(b)
	if e != nil {
		return e
	}
	for _, t := range txs {
		if e = p.engine.ValidateTransaction(ctx, t); e != nil {
			return e
		}
	}
	return nil
}

// validateFinality delegates Header.Finality to a FinalityChoice; any other
// choice requires it empty so the field can never carry unchecked bytes.
func (p *Protocol) validateFinality(ctx context.Context, parent, b Envelope) error {
	if f, ok := p.choice.(FinalityChoice); ok && p.genesis.Header.Type != ShardBlockType {
		return f.ValidateFinality(ctx, parent, b)
	}
	if len(b.Header.Finality) != 0 {
		return fmt.Errorf("unexpected finality field")
	}
	return nil
}
func (p *Protocol) validate(ctx context.Context, chain core.ChainStore, parent, b core.Block, r core.ExecutionResult, sealed bool) error {
	ctx = WithHistory(ctx, chain)
	if e := p.common(ctx, chain, parent, b); e != nil {
		return e
	}
	old, _ := Unwrap(parent)
	v, _ := Unwrap(b)
	if r.Parent != parent.ID() || r.BlockID != b.ID() || !bytes.Equal(v.Header.StateRoot, []byte(r.StateRoot)) || !bytes.Equal(v.Header.ReceiptsRoot, receiptRoot(r.Receipts)) {
		return fmt.Errorf("execution commitment mismatch")
	}
	if e := p.finalizeLinks(&v.Header, r.Receipts); e != nil {
		return e
	}
	return p.rule.Validate(ctx, chain, old, v, sealed)
}
func (p *Protocol) ValidateBlock(ctx context.Context, chain core.ChainStore, parent, b core.Block, r core.ExecutionResult) error {
	return p.validate(ctx, chain, parent, b, r, true)
}
func (p *Protocol) ValidateProposal(ctx context.Context, chain core.ChainStore, parent, b core.Block, r core.ExecutionResult) error {
	return p.validate(ctx, chain, parent, b, r, false)
}

// CommitState follows the bound scheme: flat/v1 rehashes the full state
// (O(state)); state-tree/v1 extends the parent tree (O(changes × depth)).
func (p *Protocol) CommitState(ctx context.Context, base core.StateReader, writes map[string][]byte, deletes []string) (core.Commitment, error) {
	if p.scheme == scheme.Tree {
		root, e := scheme.TreeRoot(ctx, base, writes, deletes)
		return core.Commitment(string(root[:])), e
	}
	state, e := core.MaterializeState(ctx, base, writes, deletes)
	if e != nil {
		return "", e
	}
	return core.Commitment(string(stateHash(state))), nil
}
func stateHash(state map[string][]byte) []byte {
	keys := make([]string, 0, len(state))
	for k := range state {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	data := []byte("gochainkit/composed/state/v1\x00")
	for _, k := range keys {
		data = binary.BigEndian.AppendUint64(data, uint64(len(k)))
		data = append(data, []byte(k)...)
		data = binary.BigEndian.AppendUint64(data, uint64(len(state[k])))
		data = append(data, state[k]...)
	}
	return DoubleHash(data)
}
func transactionRoot(txs [][]byte) []byte {
	data := []byte("gochainkit/composed/txs/v1\x00")
	for _, t := range txs {
		data = binary.BigEndian.AppendUint64(data, uint64(len(t)))
		data = append(data, t...)
	}
	return DoubleHash(data)
}
func receiptRoot(rs []core.Receipt) []byte {
	data := []byte("gochainkit/composed/receipts/v1\x00")
	for _, r := range rs {
		data = binary.BigEndian.AppendUint64(data, uint64(len(r.TransactionID)))
		data = append(data, []byte(r.TransactionID)...)
		data = binary.BigEndian.AppendUint64(data, uint64(len(r.Data)))
		data = append(data, r.Data...)
	}
	return DoubleHash(data)
}

func (p *Protocol) Score(ctx context.Context, h core.ChainStore, b core.Block, parent []byte) ([]byte, error) {
	e, err := Unwrap(b)
	if err != nil {
		return nil, err
	}
	return p.choice.Score(ctx, h, e, bytes.Clone(parent))
}
func (p *Protocol) Prefer(ctx context.Context, h core.ChainStore, a, b core.Block, x, y []byte) (bool, error) {
	av, e := Unwrap(a)
	if e != nil {
		return false, e
	}
	bv, e := Unwrap(b)
	if e != nil {
		return false, e
	}
	return p.choice.Prefer(ctx, h, av, bv, bytes.Clone(x), bytes.Clone(y))
}
func (p *Protocol) Finalized(ctx context.Context, h core.ChainStore, b core.Block) (core.ID, error) {
	v, e := Unwrap(b)
	if e != nil {
		return "", e
	}
	return p.choice.Finalized(ctx, h, v)
}

type baseProtocol = Protocol

// SealingProtocol exposes seal production without inventing a work score.
type SealingProtocol struct {
	*baseProtocol
	sealer SealingRule
}

type WorkProtocol struct {
	*SealingProtocol
	work WorkRule
}

func NewPoW(c Config, engine model.Engine, rule WorkRule, choice Choice) (*WorkProtocol, error) {
	p, e := New(c, engine, rule, choice)
	if e != nil {
		return nil, e
	}
	return &WorkProtocol{&SealingProtocol{p, rule}, rule}, nil
}
func (p *WorkProtocol) Work(b core.Block) (*big.Int, error) {
	v, e := Unwrap(b)
	if e != nil {
		return nil, e
	}
	return p.work.Work(v)
}
func (p *SealingProtocol) Seal(ctx context.Context, b core.Block) (core.Block, error) {
	v, e := Unwrap(b)
	if e != nil {
		return nil, e
	}
	v, e = p.sealer.Seal(ctx, v)
	if e != nil {
		return nil, e
	}
	return Wrap(v)
}

// ExecutionModel returns the immutable engine selected when constructing the protocol.
func (p *Protocol) ExecutionModel() model.Engine { return p.engine }

var _ model.Provider = (*Protocol)(nil)

// RequiresMaterialization distinguishes reference mode from the full-body default.
func (p *Protocol) RequiresMaterialization() bool { return p.cfg.ReferenceBody }
func (p *Protocol) bodyRoot(e Envelope) []byte {
	if p.cfg.ReferenceBody {
		return transactionRoot(e.References)
	}
	return transactionRoot(e.Transactions)
}
func (p *Protocol) References(b core.Block) ([]core.ID, error) {
	if !p.cfg.ReferenceBody {
		return nil, fmt.Errorf("protocol does not use references")
	}
	e, err := Unwrap(b)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(e.Header.Binding, p.binding) || !bytes.Equal(p.bodyRoot(e), e.Header.TransactionsRoot) {
		return nil, fmt.Errorf("invalid reference commitment")
	}
	out := make([]core.ID, len(e.References))
	for i, v := range e.References {
		if len(v) == 0 {
			return nil, fmt.Errorf("empty transaction reference")
		}
		out[i] = core.ID(string(v))
	}
	return out, nil
}
func (p *Protocol) Attach(b core.Block, txs []core.Transaction) (core.Block, error) {
	refs, err := p.References(b)
	if err != nil {
		return nil, err
	}
	if len(refs) != len(txs) {
		return nil, fmt.Errorf("incomplete reference body")
	}
	e, _ := Unwrap(b)
	e.Transactions = nil
	for i, t := range txs {
		if t == nil || t.ID() != refs[i] {
			return nil, fmt.Errorf("reference identity mismatch")
		}
		if err = p.engine.ValidateTransaction(context.Background(), t); err != nil {
			return nil, err
		}
		raw, err := p.engine.EncodeTransaction(t)
		if err != nil {
			return nil, err
		}
		frozen, err := p.engine.DecodeTransaction(raw)
		if err != nil {
			return nil, err
		}
		if frozen == nil || frozen.ID() != refs[i] {
			return nil, fmt.Errorf("reference codec identity mismatch")
		}
		e.Transactions = append(e.Transactions, bytes.Clone(raw))
	}
	return Wrap(e)
}

// AllowsSideBranchPruning implements cap/chain.SideBranchPruning for both the
// protocol and its branch policy. Composed blocks reference other blocks only
// by Parent, and model-visible history is confined to the parent chain, so the
// promise holds exactly when the Rule and the Choice both make it.
func (p *Protocol) AllowsSideBranchPruning() bool {
	return allowsPruning(p.rule) && allowsPruning(p.choice)
}
func allowsPruning(v any) bool {
	safe, ok := v.(chaincap.SideBranchPruning)
	return ok && safe.AllowsSideBranchPruning()
}

// NewConfirmationReader delegates branch confirmation to the selected choice.
func (p *Protocol) NewConfirmationReader(chain core.ChainStore) (shardcap.ConfirmationReader, error) {
	provider, ok := p.choice.(shardcap.ConfirmationProvider)
	if !ok {
		return nil, fmt.Errorf("composed: choice does not support shard confirmations")
	}
	return provider.NewConfirmationReader(chain)
}

// MatchesInlineBody checks the transaction commitment of an inline block.
func (e Envelope) MatchesInlineBody() bool {
	return len(e.References) == 0 && bytes.Equal(transactionRoot(e.Transactions), e.Header.TransactionsRoot)
}

// MatchesReceipts checks the ordered execution records against the header.
func (e Envelope) MatchesReceipts(rs []core.Receipt) bool {
	return bytes.Equal(receiptRoot(rs), e.Header.ReceiptsRoot)
}
