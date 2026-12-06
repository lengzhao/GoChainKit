package utxo

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	"strings"
)

const outputPrefix = "model/utxo/output/"

func (e *Engine) RequiresExecutionContext() bool { return e.maturity != 0 }
func maturityKey(key string) string {
	return "model/utxo/coinbase/" + strings.TrimPrefix(key, outputPrefix)
}

// Coin is an anchored unspent output. Spendable is evaluated at the supplied
// height; callers normally use next candidate height for wallet selection.
type Coin struct {
	Outpoint Outpoint
	Output
	Coinbase      bool
	CreatedHeight uint64
	MatureHeight  uint64
	Spendable     bool
}

// Coins lists an owner's outputs in deterministic outpoint order. It reads one
// immutable snapshot, honors cancellation, and returns caller-owned values.
func (e *Engine) Coins(ctx context.Context, s core.StateReader, owner assetcap.Address, height uint64) ([]Coin, error) {
	// Outputs are keyed by outpoint, so listing one owner scans the output
	// prefix (ascending key order) rather than the whole state.
	out := make([]Coin, 0)
	err := s.Scan(ctx, []byte(outputPrefix), func(k, data []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := string(k)
		suffix := strings.TrimPrefix(key, outputPrefix)
		if len(suffix) != 36 {
			return fmt.Errorf("corrupt outpoint")
		}
		value, err := decode(data)
		if err != nil {
			return err
		}
		if value.To != owner {
			return nil
		}
		coin := Coin{Output: value, Spendable: true}
		copy(coin.Outpoint.TransactionID[:], suffix[:32])
		coin.Outpoint.Index = binary.BigEndian.Uint32([]byte(suffix[32:]))
		metadata, err := s.Get(ctx, []byte(maturityKey(key)))
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		if err == nil {
			if len(metadata) != 16 {
				return fmt.Errorf("corrupt coinbase metadata")
			}
			coin.Coinbase = true
			coin.CreatedHeight = binary.BigEndian.Uint64(metadata)
			coin.MatureHeight = binary.BigEndian.Uint64(metadata[8:])
			coin.Spendable = height >= coin.MatureHeight
		}
		out = append(out, coin)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
