package system

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
)

// State layout. Addresses are 32 bytes, so every key below is unambiguous.
const (
	candidatesKey = "shard/elect/candidates" // concatenated candidate addresses, registration order
	vaultTotalKey = "shard/elect/vaults"     // Σ B over all vaults
	flowKey       = "shard/elect/flow"       // ElectionFlow
)

func candidateKey(c assetcap.Address) string { return "shard/elect/cand/" + string(c[:]) }
func memberIDKey(id core.ID) string {
	h := sha256.Sum256([]byte(id))
	return "shard/elect/id/" + string(h[:])
}
func memberKeyKey(k []byte, alg string) string {
	h := sha256.Sum256(append([]byte(alg+"\x00"), k...))
	return "shard/elect/key/" + string(h[:])
}
func vaultKey(c assetcap.Address) string { return "shard/elect/vault/" + string(c[:]) }
func holdingKey(c, owner assetcap.Address) string {
	return "shard/elect/hold/" + string(c[:]) + string(owner[:])
}
func ticketSeqKey(c, owner assetcap.Address) string {
	return "shard/elect/tseq/" + string(c[:]) + string(owner[:])
}
func ticketKey(c, owner assetcap.Address, n uint64) string {
	return "shard/elect/ticket/" + string(c[:]) + string(owner[:]) + string(binary.BigEndian.AppendUint64(nil, n))
}

const vaultSize = 3 * assetcap.AmountSize

func (v Vault) encode() []byte {
	return v.Pending.Units().Append(v.Total.Units().Append(v.Balance.Bytes()))
}
func decodeVault(b []byte) (Vault, error) {
	const n = assetcap.AmountSize
	if len(b) != vaultSize {
		return Vault{}, fmt.Errorf("corrupt vault record")
	}
	bal, _ := assetcap.AmountFromBytes(b[:n])
	t, _ := assetcap.AmountFromBytes(b[n : 2*n])
	p, _ := assetcap.AmountFromBytes(b[2*n:])
	v := Vault{Balance: bal, Total: assetcap.SharesOf(t), Pending: assetcap.SharesOf(p)}
	if p.Cmp(t) > 0 {
		return Vault{}, fmt.Errorf("corrupt vault record: pending above total")
	}
	return v, nil
}

func (c CandidateState) encode() []byte {
	out := binary.BigEndian.AppendUint64(nil, c.Registered)
	out = binary.BigEndian.AppendUint64(out, c.Resigned)
	return shardcap.AppendMembers(out, []valcap.Member{c.Member})
}
func decodeCandidate(b []byte) (CandidateState, error) {
	if len(b) < 16 {
		return CandidateState{}, fmt.Errorf("corrupt candidate record")
	}
	ms, rest, err := shardcap.ReadMembers(b[16:])
	if err != nil || len(rest) != 0 || len(ms) != 1 {
		return CandidateState{}, fmt.Errorf("corrupt candidate record")
	}
	return CandidateState{Member: ms[0], Registered: binary.BigEndian.Uint64(b), Resigned: binary.BigEndian.Uint64(b[8:])}, nil
}

func (k Ticket) encode() []byte {
	out := binary.BigEndian.AppendUint64(k.Shares.Units().Bytes(), k.Unlock)
	if k.Redeemed {
		out = append(out, 1)
	}
	return out
}
func decodeTicket(b []byte) (Ticket, error) {
	n := assetcap.AmountSize
	if len(b) != n+8 && !(len(b) == n+9 && b[n+8] == 1) {
		return Ticket{}, fmt.Errorf("corrupt withdrawal ticket")
	}
	s, _ := assetcap.AmountFromBytes(b[:n])
	return Ticket{Shares: assetcap.SharesOf(s), Unlock: binary.BigEndian.Uint64(b[n:]), Redeemed: len(b) == n+9}, nil
}

func readVault(ctx context.Context, st getter, c assetcap.Address) (Vault, error) {
	v, ok, err := st.Get(ctx, vaultKey(c))
	if err != nil || !ok {
		return Vault{}, err
	}
	return decodeVault(v)
}
func readCandidate(ctx context.Context, st getter, c assetcap.Address) (CandidateState, bool, error) {
	v, ok, err := st.Get(ctx, candidateKey(c))
	if err != nil || !ok {
		return CandidateState{}, false, err
	}
	s, err := decodeCandidate(v)
	return s, err == nil, err
}
func readShares(ctx context.Context, st getter, k string) (assetcap.Shares, error) {
	a, err := readAmount(ctx, st, k)
	return assetcap.SharesOf(a), err
}

// addVaultTotal moves Σ B by +add −sub.
func addVaultTotal(ctx context.Context, st store, add, sub assetcap.Amount) error {
	t, err := readAmount(ctx, st, vaultTotalKey)
	if err != nil {
		return err
	}
	if t, err = t.Add(add); err != nil {
		return errVaultTotalOverflow
	}
	if t, err = t.Sub(sub); err != nil {
		return fmt.Errorf("corrupt vault total: %w", err)
	}
	return setAmount(ctx, st, vaultTotalKey, t)
}

func readCandidates(ctx context.Context, st getter) ([]assetcap.Address, error) {
	list, _, err := st.Get(ctx, candidatesKey)
	if err != nil {
		return nil, err
	}
	if len(list)%32 != 0 {
		return nil, fmt.Errorf("corrupt candidate list")
	}
	out := make([]assetcap.Address, 0, len(list)/32)
	for i := 0; i < len(list); i += 32 {
		out = append(out, assetcap.Address(list[i:i+32]))
	}
	return out, nil
}

var errVaultTotalOverflow = errors.New("vault total overflow")

func readU64(ctx context.Context, st getter, k string) (uint64, error) {
	v, ok, err := st.Get(ctx, k)
	if err != nil || !ok {
		return 0, err
	}
	if len(v) != 8 {
		return 0, fmt.Errorf("corrupt election value %q", k)
	}
	return binary.BigEndian.Uint64(v), nil
}
func setU64(ctx context.Context, st store, k string, v uint64) error {
	return st.Set(ctx, k, binary.BigEndian.AppendUint64(nil, v))
}

// Stakes are 16-byte amounts; absent means zero.
func readAmount(ctx context.Context, st getter, k string) (assetcap.Amount, error) {
	v, ok, err := st.Get(ctx, k)
	if err != nil || !ok {
		return assetcap.Amount{}, err
	}
	a, err := assetcap.AmountFromBytes(v)
	if err != nil {
		return assetcap.Amount{}, fmt.Errorf("corrupt election value %q", k)
	}
	return a, nil
}
func setAmount(ctx context.Context, st store, k string, v assetcap.Amount) error {
	return st.Set(ctx, k, v.Bytes())
}
