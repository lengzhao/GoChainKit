package system

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/internal/view"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
)

// SystemContract selects a fixed Go implementation. Addresses are values,
// never mutable global variables or accounts supplied by a manifest.
type SystemContract byte

const (
	ShardManager SystemContract = 1
	Election     SystemContract = 2
	Treasury     SystemContract = 3
	Governance   SystemContract = 4
	CrossShard   SystemContract = 5
)

func (c SystemContract) Address() assetcap.Address {
	return assetcap.Address{0: 0xff, 1: 'G', 2: 'C', 3: 'K', 31: byte(c)}
}
func IsSystemAddress(a assetcap.Address) bool {
	c := SystemContract(a[31])
	return c >= ShardManager && c <= CrossShard && a == c.Address()
}

type CreatePayload struct {
	ID, Activation uint64
	Members        []ShardMember
	Burn           assetcap.Amount
}
type CandidatePayload struct {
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
type StakeArgs struct{ Amount assetcap.Amount }
type VoteArgs struct {
	Child *uint64
	Vote  *Vote
}

type NativeInput struct {
	Method string
	Args   json.RawMessage
}

type feePolicy uint8

const (
	localFee feePolicy = iota
	routedFee
	noMinimum
)

type method struct {
	fee      feePolicy
	contract SystemContract

	args func() any
}

func argument[T any]() any { return new(T) }

var methods = map[string]method{
	"Transfer":          {routedFee, CrossShard, argument[TransferArgs]},
	"CreateShard":       {localFee, ShardManager, argument[CreatePayload]},
	"SetCreateFee":      {localFee, Governance, argument[SetCreateFeeArgs]},
	"Stake":             {noMinimum, Election, argument[StakeArgs]},
	"Unstake":           {noMinimum, Election, argument[StakeArgs]},
	"Vote":              {noMinimum, Election, argument[VoteArgs]},
	"RegisterCandidate": {localFee, Election, argument[CandidatePayload]},
	"Delegate":          {routedFee, Election, argument[DelegatePayload]},
	"Unbond":            {localFee, Election, argument[UnbondPayload]},
	"Redeem":            {localFee, Election, argument[RedeemPayload]},
	"Resign":            {localFee, Election, argument[struct{}]},
}

type Invocation struct {
	execution.Metadata
	Method string
	Args   any
	spec   method
}

func (c SystemContract) Call(name string, args any) (execution.CallPayload, error) {
	m, ok := methods[name]
	if !ok || m.contract != c {
		return execution.CallPayload{}, fmt.Errorf("unknown native method %q", name)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return execution.CallPayload{}, err
	}
	input, err := json.Marshal(NativeInput{name, raw})
	return execution.CallPayload{Contract: c.Address(), Input: input}, err
}

func Decode(meta execution.Metadata, p execution.CallPayload) (Invocation, error) {
	var t Invocation
	if p.GasLimit != 0 {
		return t, fmt.Errorf("native calls require zero gas limit")
	}
	var in NativeInput
	if err := jsoncodec.Canonical(p.Input, &in); err != nil {
		return t, err
	}
	m, ok := methods[in.Method]
	if !ok || m.contract.Address() != p.Contract {
		return t, fmt.Errorf("unknown system contract method %q", in.Method)
	}
	args := m.args()
	if err := jsoncodec.Canonical(in.Args, args); err != nil {
		return t, err
	}
	return Invocation{meta, in.Method, args, m}, nil
}
func (t Invocation) Creation() *CreateShard {
	p := t.Args.(*CreatePayload)
	return &CreateShard{Parent: p.ID >> 1, Right: p.ID&1 != 0, Activation: p.Activation, Members: p.Members}
}
func (t Invocation) Amount() assetcap.Amount {
	switch p := t.Args.(type) {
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
	case *StakeArgs:
		return p.Amount
	}
	return assetcap.Amount{}
}
func (t Invocation) Target() assetcap.Address {
	switch p := t.Args.(type) {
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
	case *VoteArgs:
		return p.Child
	}
	return nil
}

func (t Invocation) Cost() (assetcap.Amount, error) {
	if t.Method == "Unstake" || t.Method == "SetCreateFee" {
		return t.Fee, nil
	}
	return t.Amount().Add(t.Fee)
}
func (t Invocation) routed() bool {
	return t.spec.fee == routedFee && t.Destination() != nil
}

// MinimumFee is shared by wallet quotes and on-chain validation.
func (t Invocation) MinimumFee(rule FeeRule) assetcap.Amount {
	if t.spec.fee == noMinimum {
		return assetcap.Amount{}
	}
	if t.routed() {
		return rule.CrossTransfer
	}
	return rule.Transfer
}

func (t Invocation) CheckFee(rule FeeRule) error {
	min := t.MinimumFee(rule)
	if t.Fee.Less(min) {
		return fmt.Errorf("fee %s below this chain's minimum %s", t.Fee, min)
	}
	return nil
}
func (t Invocation) MaxBytes() int {
	switch t.Method {
	case "CreateShard", "Vote":
		return 64 << 10

	}
	return 4096
}
func (t Invocation) Validate() error {
	if _, err := t.Cost(); err != nil {
		return err
	}
	switch t.spec.contract {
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
		if t.isGovernance() {
			if t.Method == "Vote" && (t.Shard == nil || t.Destination() == nil || *t.Destination()>>1 != *t.Shard) {
				return fmt.Errorf("vote names a child of its executing shard")
			}
			return t.checkGovernanceShape()
		}
		if t.Destination() != nil && (t.Shard == nil || *t.Destination() == *t.Shard) {
			return fmt.Errorf("cross-shard delegation needs source")
		}
		return t.checkVaultShape()
	}
	return nil
}
func (e *Engine) Check(t Invocation) error {
	if e.shard == nil || t.Shard == nil {
		return fmt.Errorf("system contracts require a shard")
	}

	if t.isGovernance() && (e.shard.Governance == nil) {
		return fmt.Errorf("governance transactions are not enabled on this chain")
	}
	// A neighbor's account votes without elections on its own shard.
	if t.isVault() && (e.shard.Election == nil && !(t.Method == "Delegate" && t.Destination() != nil)) {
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
	if t.Method == "RegisterCandidate" {
		return e.verifyCandidate(ctx, t, chain)
	}
	return nil
}

type dryStore struct{ *view.View }

func (v dryStore) Delete(_ context.Context, k string) error { v.View.Delete(k); return nil }

func (v dryStore) Set(_ context.Context, k string, b []byte) error { v.View.Set(k, b); return nil }
func (e *Engine) Preflight(ctx context.Context, s core.StateReader, tx core.Transaction, t Invocation, rule FeeRule, b *shardcap.Block, next bool) error {
	st := dryStore{view.New(s)}
	if t.Method == "CreateShard" {
		if err := e.checkCreate(ctx, st, t.Amount(), t.Creation(), b.Slot); err != nil {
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
	if t.isVault() && next {
		_, _, _, err := e.vaultOp(ctx, st, tx, t, rule, b, &execution.Sender{Block: b, Tx: tx, Quota: b.Layout.Quota()})
		if d, ok := err.(*core.TransactionError); ok && d.Disposition == core.TransactionRejected {
			return err
		}
	}
	return nil
}
func (e *Engine) BeginBlock(ctx context.Context, st store, b *shardcap.Block) error {
	if err := e.promoteMembers(ctx, st, b.Slot-activation(b)); err != nil {
		return err
	}
	return e.termStep(ctx, st, b)
}
func (e *Engine) Call(ctx context.Context, c *execution.Context, input []byte) (r execution.Result, err error) {
	t, err := Decode(c.Metadata, execution.CallPayload{Contract: c.Address(), Input: input, GasLimit: c.GasLimit})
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

type preparedCall struct {
	engine     *Engine
	invocation Invocation
}

// Prepared binds an already decoded and verified invocation to its handler.
func (e *Engine) Prepared(t Invocation) execution.Contract { return preparedCall{e, t} }
func (p preparedCall) Call(ctx context.Context, c *execution.Context, _ []byte) (execution.Result, error) {
	return p.engine.execute(ctx, c, p.invocation)
}
func (e *Engine) execute(ctx context.Context, c *execution.Context, t Invocation) (r execution.Result, err error) {
	r.Receipt.Contract = fmt.Sprintf("contract_%x", c.Contract)
	st, tx, b, outbound, rule := c, c.Tx, c.Block, c.Outbound, c.Rule
	switch t.spec.contract {
	case CrossShard:
		r, err = e.transfer(ctx, c, t)
		r.Receipt.Contract = fmt.Sprintf("contract_%x", c.Contract)
	case Governance:
		r.Receipt.Output, r.Fee, err = e.setCreateFee(ctx, st, tx, t, rule, b)
	case ShardManager:
		r.Receipt.Output, r.Fee, r.Burn, err = e.createShard(ctx, st, tx, t, rule, b)
	case Election:
		if t.isGovernance() {
			r.Receipt.Output, r.Fee, err = e.govern(ctx, st, tx, t, rule, b, outbound)
		} else {
			r.Receipt.Output, r.Fee, r.Out, err = e.vaultOp(ctx, st, tx, t, rule, b, outbound)
		}
	}
	return
}

var _ execution.Contract = (*Engine)(nil)

// MustCall is for statically known constructors and test fixtures.
func (c SystemContract) MustCall(method string, args any) *execution.CallPayload {
	p, err := c.Call(method, args)
	if err != nil {
		panic(err)
	}
	return &p
}
func (t Invocation) Encode() (execution.CallPayload, error) {
	return t.spec.contract.Call(t.Method, t.Args)
}
