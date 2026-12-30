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

// Quote is the minimum Fee of t on chain shard: the chain's transfer or
// cross-shard minimum, or GasLimit × gas price for contracts.
func Quote(p *query.Platform, shard uint64, t account.Transaction) (assetcap.Amount, error) {
	ps, ok := p.Shard(shard)
	if !ok {
		return assetcap.Amount{}, fmt.Errorf("shard %d not in platform (shards %v)", shard, p.IDs())
	}
	return account.MinimumFee(t, ps.Fees, account.DefaultGasSchedule.GasPrice)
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
