package system

import (
	"context"
	"errors"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// SystemContract selects a fixed Go implementation. Addresses are values,
// never mutable global variables or accounts supplied by a manifest.
type SystemContract byte

const (
	ShardManager    SystemContract = 1
	Election        SystemContract = 2
	Treasury        SystemContract = 3
	Governance      SystemContract = 4
	CrossShard      SystemContract = 5
	Asset           SystemContract = 6
	ContractManager SystemContract = 7
)

func (c SystemContract) Address() assetcap.Address {
	return assetcap.Address{0: 0xff, 1: 'G', 2: 'C', 3: 'K', 31: byte(c)}
}

// Reserved covers the whole native range, including currently unassigned IDs.
func Reserved(a assetcap.Address) bool { return SystemContract(a[31]).Address() == a }

func IsSystemAddress(a assetcap.Address) bool {
	c := SystemContract(a[31])
	return c >= ShardManager && c <= ContractManager && a == c.Address()
}

type CreatePayload struct {
	ID, Activation uint64
	Members        []shardcap.ShardMember
	Burn           assetcap.Amount
}
type CandidatePayload struct {
	ToShard   *uint64 `json:",omitempty"`
	Candidate *Candidate
	Stake     assetcap.Amount
}
type DelegatePayload struct {
	ToShard   *uint64 `json:",omitempty"`
	Candidate assetcap.Address
	Amount    assetcap.Amount
}
type UnbondPayload struct {
	Candidate assetcap.Address
	Shares    *assetcap.Shares
}
type RedeemPayload struct {
	Candidate assetcap.Address
	TicketID  uint64
}

// Policy is part of the consensus binding. No permission is inferred from
// a method name or the shape of its arguments.
type Policy uint16

const (
	View Policy = 1 << iota
	Traversal
	SignedOnly
	NestedOnly
	Ledger
	Deployment
	Indexed
	CandidateProof
	CreationCheck
	GovernorOnly
	VaultPayout
)

func (p Policy) Has(flag Policy) bool { return p&flag != 0 }

type definition struct {
	newArgs func() any
	gas     uint64
	run     handler
	policy  Policy
	extra   func(any) uint64
}

func define[T any](gas uint64, run handler, flags ...Policy) definition {
	d := definition{newArgs: func() any { return new(T) }, gas: gas, run: run}
	for _, p := range flags {
		d.policy |= p
	}
	return d
}
func (d definition) variable(cost func(any) uint64) definition { d.extra = cost; return d }

type method struct {
	contract SystemContract
	definition
}

// VisitMethods supplies the built-ins to the same registry as node extensions.
func VisitMethods(visit func(SystemContract, string, uint64, Policy)) {
	for id, table := range methods {
		for name, d := range table {
			visit(id, name, d.gas, d.policy)
		}
	}
}

const QueryBudget uint64 = 65536

func (d definition) limit(args any) uint64 {
	if d.extra != nil {
		return d.gas + d.extra(args)
	}
	return d.gas
}
func (t Invocation) Readable() bool { return t.spec.policy.Has(View) }
func (t Invocation) Gas() uint64    { return t.spec.limit(t.Args) }

type Transfer struct {
	To     assetcap.Address
	Amount assetcap.Amount
}

// noArgs methods use the empty byte string, not a nested argument wrapper.
type noArgs struct{}

var methods map[SystemContract]map[string]definition

type Invocation struct {
	execution.Metadata
	Method string
	Args   any
	spec   method
}

func (c SystemContract) Call(name string, args any) (execution.Call, error) {
	d, ok := methods[c][name]
	if !ok {
		return execution.Call{}, fmt.Errorf("unknown native method %q", name)
	}
	limit := d.limit(args)
	if d.policy.Has(Traversal) {
		limit = QueryBudget
	}
	if _, ok := d.newArgs().(*noArgs); ok {
		switch args.(type) {
		case nil, noArgs, *noArgs, struct{}:
		default:
			return execution.Call{}, fmt.Errorf("unexpected arguments")
		}
		return execution.Call{Contract: c.Address(), Method: name, GasLimit: limit}, nil
	}
	if d.policy.Has(Deployment) {
		return execution.Call{}, fmt.Errorf("use account.DeployCall with an explicit gas limit")
	}
	if _, fixed := d.newArgs().(*Transfer); fixed {
		v, ok := args.(Transfer)
		if ptr, isPtr := args.(*Transfer); isPtr && ptr != nil {
			v, ok = *ptr, true
		}
		if !ok {
			return execution.Call{}, fmt.Errorf("expected system.Transfer")
		}
		raw := v.Amount.Append(append(make([]byte, 0, 48), v.To[:]...))
		return execution.Call{Contract: c.Address(), Method: name, Args: raw, GasLimit: limit}, nil
	}
	raw, err := wirecodec.Marshal(args)
	return execution.Call{Contract: c.Address(), Method: name, Args: raw, GasLimit: limit}, err
}
func Decode(meta execution.Metadata, p execution.Call) (Invocation, error) {
	c := SystemContract(p.Contract[31])
	f := methods[c][p.Method]
	if f.run == nil || c.Address() != p.Contract {
		return Invocation{}, fmt.Errorf("unknown system contract method %q", p.Method)
	}
	args := f.newArgs()
	if _, ok := args.(*noArgs); ok {
		if len(p.Args) != 0 {
			return Invocation{}, fmt.Errorf("unexpected arguments")
		}
	} else if t, ok := args.(*Transfer); ok {
		if len(p.Args) != 48 {
			return Invocation{}, fmt.Errorf("invalid transfer arguments")
		}
		copy(t.To[:], p.Args[:32])
		amount, err := assetcap.AmountFromBytes(p.Args[32:])
		if err != nil {
			return Invocation{}, err
		}
		t.Amount = amount
	} else if err := wirecodec.Unmarshal(p.Args, args); err != nil {
		return Invocation{}, err
	}
	return Invocation{meta, p.Method, args, method{c, f}}, nil
}
func (t Invocation) Creation() *CreateShard {
	p := t.Args.(*CreatePayload)
	return &CreateShard{Parent: p.ID >> 1, Right: p.ID&1 != 0, Activation: p.Activation, Members: p.Members}
}
func (t Invocation) Amount() assetcap.Amount {
	switch p := t.Args.(type) {
	case *Transfer:
		return p.Amount
	case *TransferArgs:
		return p.Amount
	case *CandidatePayload:
		return p.Stake
	case *CreatePayload:
		return p.Burn
	case *DelegatePayload:
		return p.Amount
	case *SetCreateFeeArgs:
		return p.CreateFee
	}
	return assetcap.Amount{}
}
func (t Invocation) Target() assetcap.Address {
	switch p := t.Args.(type) {
	case *CandidatePayload:
		return t.Sender()
	case *TransferArgs:
		return p.To
	case *DelegatePayload:
		return p.Candidate
	case *RedeemPayload:
		return p.Candidate
	case *UnbondPayload:
		return p.Candidate
	}
	return assetcap.Address{}
}
func (t Invocation) Destination() *uint64 {
	switch p := t.Args.(type) {
	case *TransferArgs:
		return &p.DstShard
	case *DelegatePayload:
		return p.ToShard
	case *CandidatePayload:
		return p.ToShard
	}
	return nil
}

// Principal is the amount a system method must collect into its vault,
// outbound escrow or burn, excluding fees and governance parameters.
func (t Invocation) Principal() assetcap.Amount {
	if t.spec.contract == Governance || t.spec.contract == Asset {
		return assetcap.Amount{}
	}
	return t.Amount()
}
func (t Invocation) routed() bool {
	return t.Destination() != nil
}

func (t Invocation) MaxBytes() int {
	if t.spec.policy.Has(CreationCheck) {
		return 64 << 10
	}
	return 4096
}
func (t Invocation) DirectSpend() assetcap.Amount {
	if p, ok := t.Args.(*Transfer); ok {
		return p.Amount
	}
	return assetcap.Amount{}
}
func (t Invocation) Validate() error {
	if t.spec.policy.Has(NestedOnly) {
		return fmt.Errorf("nested method only")
	}
	if t.Readable() {
		return nil
	}
	switch t.spec.contract {
	case Asset:
		if t.DirectSpend().IsZero() {
			return fmt.Errorf("invalid top-level asset method or amount")
		}

	case CrossShard:
		if t.Shard == nil || *t.Destination() == *t.Shard || *t.Destination() == 0 || t.Amount().IsZero() {
			return fmt.Errorf("invalid cross-shard transfer")
		}
	case ShardManager:
		if t.Amount().IsZero() {
			return fmt.Errorf("invalid shard creation request")
		}
		return t.Creation().checkShape()
	case Governance:
		if t.Amount().IsZero() {
			return fmt.Errorf("invalid create fee update")
		}
	case Election:
		if t.Destination() != nil && (t.Shard == nil || *t.Destination() == *t.Shard) {
			return fmt.Errorf("cross-shard election call needs a distinct source")
		}
		return t.checkVaultShape()
	}
	return nil
}
func (e *Engine) Check(t Invocation) error {
	if t.spec.contract == Asset {
		return nil
	}
	if e.shard == nil || t.Shard == nil {
		return fmt.Errorf("system contracts require a shard")
	}

	// The destination alone selects the registration bond and election rules.
	if t.isVault() && e.shard.Election == nil && !t.routed() {
		return fmt.Errorf("vault transactions are not enabled on this chain")
	}
	if t.Destination() != nil && *t.Destination() == 0 {
		return fmt.Errorf("transaction to shard 0")
	}
	if err := e.checkManagementKind(t); err != nil {
		return err
	}
	return nil
}
func (e *Engine) Verify(ctx context.Context, t Invocation, chain core.ID) error {
	if t.spec.policy.Has(CandidateProof) {
		return e.verifyCandidate(ctx, t, chain)
	}
	return nil
}

type dryStore struct{ *view.View }

func (v dryStore) Delete(_ context.Context, k string) error { v.View.Delete(k); return nil }

func (v dryStore) Set(_ context.Context, k string, b []byte) error { v.View.Set(k, b); return nil }
func (e *Engine) Preflight(ctx context.Context, s core.StateReader, tx core.Transaction, t Invocation, b *shardcap.Block, next bool) error {
	st := dryStore{view.New(s)}
	if t.spec.policy.Has(CreationCheck) {
		if err := e.checkCreate(ctx, e.scope(st, ShardManager), t.Amount(), t.Creation(), b); err != nil {
			return &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
		}
	}
	if t.routed() {
		dst := *t.Destination()
		m, err := b.Layout.Route(b.Slot, [shardcap.HashSize]byte{}, dst, shardcap.Call{From: t.spec.contract.Address(), Contract: t.spec.contract.Address(), Input: []byte{1}}.Encode())
		if err == nil && m.NextHop != dst {
			err = fmt.Errorf("shard %d is not a neighbor of shard %d", dst, e.shard.ID)
		}
		if err != nil {
			return &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
		}
	}
	if t.isVault() && next && !t.Readable() {
		_, _, err := e.vaultOp(ctx, e.scope(st, Election), tx, t, b, &execution.Sender{Block: b, Tx: tx, Quota: b.Layout.Quota()})
		if d, ok := err.(*core.TransactionError); ok && d.Disposition == core.TransactionRejected {
			return err
		}
	}
	return nil
}
func (e *Engine) BeginBlock(ctx context.Context, st store, b *shardcap.Block) error {
	if err := e.applyLaunches(ctx, st, b); err != nil {
		return err
	}
	if activation(b) > 0 && b.Slot > activation(b) && b.Slot-activation(b) <= 2*b.Layout.Delay {
		if !b.Placeholder {
			return fmt.Errorf("startup requires a placeholder block")
		}
		if b.Slot-activation(b) == 2*b.Layout.Delay {
			read := shardcap.ReadMembers
			cfg := e.election()
			if cfg != nil && cfg.Seats == shardcap.MaxCommitteeMembers {
				read = shardcap.ReadCommittee
			}
			ms, rest, err := read(b.ParentSnapshot)
			if err != nil || len(rest) != 0 || (cfg != nil && cfg.Seats == shardcap.MaxCommitteeMembers && len(ms) != shardcap.MaxCommitteeMembers) {
				return fmt.Errorf("invalid inherited members")
			}
			return st.Set(ctx, shardcap.MembersKey, shardcap.EncodeActive(0, ms))
		}
		return nil
	}
	if err := e.promoteMembers(ctx, st, b.Slot-activation(b)); err != nil {
		return err
	}
	return e.termStep(ctx, st, b)
}
func (e *Engine) Call(ctx context.Context, c *execution.Context, input []byte) (r execution.Result, err error) {
	t, err := Decode(c.Metadata, execution.Call{Contract: c.Address(), Method: c.Method, Args: input, GasLimit: c.GasLimit})
	if err != nil {
		return r, err
	}
	if err = t.Validate(); err != nil {
		return r, err
	}
	if err = e.Check(t); err != nil {
		return r, err
	}
	return e.execute(ctx, c, t)
}

// ExecutePrepared consumes the decoder-bound handler, never caller-supplied code.
func (e *Engine) ExecutePrepared(ctx context.Context, c *execution.Context, t *Invocation) (execution.Result, error) {
	return e.execute(ctx, c, *t)
}
func (e *Engine) execute(ctx context.Context, c *execution.Context, t Invocation) (r execution.Result, err error) {
	if t.spec.contract.Address() != c.Contract || t.Method != c.Method {
		return r, fmt.Errorf("prepared call target mismatch")
	}
	r.Receipt.Contract = receiptAddresses[t.spec.contract]
	cost := t.Gas()
	if cost > c.GasLimit {
		r.Receipt.Status = "outOfGas"
		r.Receipt.Contract = ""
		r.Receipt.GasUsed = c.GasLimit
		return r, nil
	}
	defer func() {
		if r.Receipt.GasUsed == 0 {
			r.Receipt.GasUsed = cost
		}
	}()

	if amount := t.Principal(); !amount.IsZero() {
		// Principal is locked, burned or sent in this same invocation.
		if err = collectInto(ctx, c.Store, c.Caller(), c.Allowance, amount, nil); err != nil {
			if errors.Is(err, ErrFunds) {
				r.Receipt.Status = "revert"
				r.Receipt.Contract = ""
				return r, nil
			}
			return r, err
		}
	}
	if t.Readable() && !t.spec.policy.Has(Ledger) {
		return t.spec.run(ctx, e, c, t, r)
	}
	// Asset owns the ledger. No other business handler receives the raw store.
	if t.spec.contract != Asset {
		scoped := *c
		scoped.Store = e.scope(c.Store, t.spec.contract)
		result, err := t.spec.run(ctx, e, &scoped, t, r)
		if err == nil && t.spec.policy.Has(VaultPayout) {
			amount, decodeErr := assetcap.AmountFromBytes(result.Receipt.Output)
			if decodeErr != nil {
				return r, decodeErr
			}
			err = CreditBalance(ctx, c.Store, c.Caller(), amount)
		}
		return result, err
	}
	return t.spec.run(ctx, e, c, t, r)
}

type handler func(context.Context, *Engine, *execution.Context, Invocation, execution.Result) (execution.Result, error)

var receiptAddresses [ContractManager + 1]string

func init() {
	methods = map[SystemContract]map[string]definition{
		Asset: assetMethods, Treasury: treasuryMethods,
		ContractManager: {"Deploy": define[[]byte](1, nil, Deployment|SignedOnly)},
		CrossShard:      crossMethods,
		ShardManager:    managerMethods,
		Governance:      governanceMethods,
		Election:        electionMethods,
	}

	for id, table := range methods {
		receiptAddresses[id] = fmt.Sprintf("contract_%x", id.Address())
		names := make([]string, 0, len(table))
		for name, def := range table {
			p := def.policy
			if def.gas == 0 || def.newArgs == nil ||
				(def.run == nil) != p.Has(Deployment) ||
				p.Has(Traversal|Indexed) && !p.Has(View) ||
				p.Has(NestedOnly) && p.Has(SignedOnly) ||
				p.Has(VaultPayout) && id != Election ||
				p.Has(Ledger) != (id == Asset) {
				panic("incomplete native method")
			}
			names = append(names, name)
		}
		if err := capcontract.CheckMethods(names); err != nil {
			panic(err)
		}

	}
}

var _ execution.Contract = (*Engine)(nil)

// MustCall is for statically known constructors and test fixtures.
func (c SystemContract) MustCall(method string, args any) execution.Call {
	p, err := c.Call(method, args)
	if err != nil {
		panic(err)
	}
	return p
}
func (t Invocation) Encode() (execution.Call, error) {
	return t.spec.contract.Call(t.Method, t.Args)
}

// Child decodes a VM payload or directly assigns a Go value. The caller is
// bound by the executor. Signer-bound registration cannot be delegated.
func (e *Engine) Child(meta execution.Metadata, to assetcap.Address, name string, args capcontract.Arguments) (Invocation, error) {
	id := SystemContract(to[31])
	d, ok := methods[id][name]
	if !ok || id.Address() != to || d.policy.Has(Ledger|SignedOnly|View) || args.Len() != 1 {
		return Invocation{}, capcontract.ErrRejected
	}
	t := Invocation{meta, name, d.newArgs(), method{id, d}}
	if err := args.Decode(0, t.Args); err != nil {
		var raw []byte
		if args.Decode(0, &raw) != nil || len(raw) > t.MaxBytes() {
			return Invocation{}, capcontract.ErrRejected
		}
		decoded, err := Decode(meta, execution.Call{Contract: to, Method: name, Args: raw})
		if err != nil {
			return Invocation{}, capcontract.ErrRejected
		}
		t = decoded
	}
	if t.Validate() != nil || e.Check(t) != nil {
		return Invocation{}, capcontract.ErrRejected
	}
	return t, nil
}
