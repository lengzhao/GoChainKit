package system

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/model/execution"
)

type vaultTestStore struct {
	lockStore
	readFail, writeFail string
	fault               error
}

func (s vaultTestStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	if key == s.readFail {
		return nil, false, s.fault
	}
	b, ok := s.lockStore[key]
	return b, ok, nil
}

func (s vaultTestStore) Set(ctx context.Context, key string, data []byte) error {
	if key == s.writeFail {
		return s.fault
	}
	return s.lockStore.Set(ctx, key, data)
}

func vaultFixture(c asset.Address) (*Engine, vaultTestStore) {
	e := New(&ShardConfig{ID: 2, Election: &ElectionConfig{TermSlots: 60, Seats: 1, MinSelfStake: asset.Units(1)}}, nil)
	cand := CandidateState{Registered: 1, Member: validator.Member{ID: "one", Key: signer.PublicKey{Algorithm: "ed25519", Bytes: make([]byte, 32)}}}
	return e, vaultTestStore{lockStore: lockStore{candidateKey(c): cand.encode()}, fault: errors.New("store unavailable")}
}

func TestInboundStakeStoreFailureAborts(t *testing.T) {
	c, owner := asset.Address{1}, asset.Address{2}
	transfer := shard.Transfer{From: owner, To: c, Amount: asset.Units(10)}
	for _, k := range []string{candidateKey(c), vaultKey(c), holdingKey(c, owner), vaultTotalKey} {
		for _, write := range []bool{false, true} {
			if write && k == candidateKey(c) {
				continue
			}
			e, st := vaultFixture(c)
			if write {
				st.writeFail = k
			} else {
				st.readFail = k
			}
			_, data, err := e.creditStake(t.Context(), st, &shard.Block{Slot: 2}, shard.Envelope{Origin: 1}, ReceiveStake, transfer.Encode())
			if !errors.Is(err, st.fault) || data != nil || st.lockStore[execution.Key(owner)] != nil {
				t.Errorf("key=%q write=%t: unexpected refund or missing error: %v", strings.Split(k, "\x00")[0], write, err)
			}
		}
	}
}

func TestVaultRewardPenaltyAccounting(t *testing.T) {
	ctx := t.Context()
	c := asset.Address{1}
	e, st := vaultFixture(c)
	shares, err := depositInto(ctx, st, c, c, asset.Units(100))
	if err != nil {
		t.Fatal(err)
	}
	if err = e.RewardVault(ctx, st, c, asset.Units(20)); err != nil {
		t.Fatal(err)
	}
	cut, err := e.SlashVault(ctx, st, c, asset.Ratio{Num: 1, Den: 4})
	if err != nil || cut != asset.Units(30) {
		t.Fatalf("cut %v: %v", cut, err)
	}
	v, err := readVault(ctx, st, c)
	if err != nil || v.Balance != asset.Units(90) || v.Total != shares {
		t.Fatalf("vault %+v: %v", v, err)
	}
	total, err := readAmount(ctx, st, vaultTotalKey)
	if err != nil || total != v.Balance {
		t.Fatalf("total %v: %v", total, err)
	}
	flow, err := readFlow(ctx, st)
	if err != nil || flow.Rewarded != asset.Units(20) || flow.Slashed != cut {
		t.Fatalf("flow %+v: %v", flow, err)
	}
	rows, err := readRanking(ctx, st)
	if err != nil || len(rows) != 1 || rows[0].Stake != v.Balance {
		t.Fatalf("ranking %+v: %v", rows, err)
	}
}

func TestInboundStakeOverflowCreditsPrincipal(t *testing.T) {
	ctx := t.Context()
	c, owner := asset.Address{1}, asset.Address{2}
	e, st := vaultFixture(c)
	st.lockStore[vaultTotalKey] = asset.MaxAmount.Bytes()
	transfer := shard.Transfer{From: owner, To: c, Amount: asset.Units(10)}
	_, data, err := e.creditStake(ctx, st, &shard.Block{Slot: 2}, shard.Envelope{Origin: 1}, ReceiveStake, transfer.Encode())
	if err != nil {
		t.Fatal(err)
	}
	var result StakeResult
	if err := wirecodec.Unmarshal(data, &result); err != nil || result.Status != StakeCredited || result.Reason != "vault total overflow" {
		t.Fatalf("unexpected result: %+v %v", result, err)
	}
	balance, _, err := execution.Read(ctx, st, owner)
	if err != nil || balance != transfer.Amount || st.lockStore[vaultKey(c)] != nil || st.lockStore[holdingKey(c, owner)] != nil {
		t.Fatalf("balance %v: %v", balance, err)
	}
}

func TestInboundRegistrationFailures(t *testing.T) {
	owner := asset.Address{2}
	m := validator.Member{ID: "new", Key: signer.PublicKey{Algorithm: "ed25519", Bytes: make([]byte, 32)}}
	p := shard.Transfer{From: owner, To: owner, Amount: asset.Units(1)}
	args := shard.AppendMembers(p.Encode(), []validator.Member{m})
	for _, k := range []string{vaultTotalKey, memberIDKey(m.ID), memberKeyKey(m.Key.Bytes, m.Key.Algorithm), candidateKey(owner), candidatesKey, vaultKey(owner), holdingKey(owner, owner)} {
		e, st := vaultFixture(asset.Address{1})
		st.writeFail = k
		_, data, err := e.creditStake(t.Context(), st, &shard.Block{Slot: 2}, shard.Envelope{Origin: 1}, ReceiveCandidate, args)
		if !errors.Is(err, st.fault) || data != nil || st.lockStore[execution.Key(owner)] != nil {
			t.Fatalf("%q: write failure credited: %v", k, err)
		}
	}
	p.To = asset.Address{3}
	for _, bad := range [][]byte{nil, args[:len(args)-1], append(args, 1), shard.AppendMembers(p.Encode(), []validator.Member{m})} {
		if _, _, err := DecodeStake(ReceiveCandidate, bad); err == nil {
			t.Fatal("accepted malformed registration")
		}
	}
}
