package accountwallet

import (
	"encoding/base64"
	"errors"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/account"
)

// Quote returns the default signing cap. Dynamic shards reserve a 25%
// margin above the current gas reservation, bounded by the policy maximum.
func Quote(p *query.Platform, shard uint64, t account.Transaction) (assetcap.Amount, error) {
	ps, ok := p.Shard(shard)
	if !ok {
		return assetcap.Amount{}, fmt.Errorf("shard %d not in platform (shards %v)", shard, p.IDs())
	}
	reserve, err := account.MinimumFee(t, ps.Fees, account.DefaultGasSchedule.GasPrice)
	if err != nil || ps.MaxGasPrice.IsZero() {
		return reserve, err
	}
	limit, err := ps.MaxGasPrice.MulUint64(t.GasLimit)
	if err != nil || limit.Less(reserve) {
		return assetcap.Amount{}, errors.New("invalid fee policy bounds")
	}
	return assetcap.SuggestedCap(reserve, limit)
}

// DecodeSigned decodes the signed transaction.
func DecodeSigned(s query.Signed) (account.Transaction, error) {
	if s.Shard == 0 {
		return account.Transaction{}, errors.New("signed transaction: shard required")
	}
	return decodeSignedData(s.Data, s.Shard)
}

// A wire-only transaction has no external routing assertion. Its own shard
// remains mandatory even when the caller does not supply an expected shard.
func decodeSignedData(encoded string, expected uint64) (account.Transaction, error) {
	data, e := base64.StdEncoding.DecodeString(encoded)
	if e != nil {
		return account.Transaction{}, fmt.Errorf("signed transaction data: %w", e)
	}
	var t account.Transaction
	if e = wirecodec.Unmarshal(data, &t); e != nil {
		return account.Transaction{}, fmt.Errorf("signed transaction data: %w", e)
	}
	if t.Shard == nil || *t.Shard == 0 || (expected != 0 && *t.Shard != expected) {
		return account.Transaction{}, errors.New("signed transaction: shard does not match its data")
	}
	return t, nil
}
