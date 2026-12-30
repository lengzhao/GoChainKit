package accountwallet

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	q "github.com/lengzhao/GoChainKit/cap/query/account"
	abi "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/model/account"
)

func (p *Platform) build(shard, nonce uint64, kind int, c account.Call) (Tx, error) {
	if nonce == 0 {
		return Tx{}, errors.New("nonce required")
	}
	t := Tx{Kind: kind, Shard: account.ShardID(shard), Nonce: nonce, To: c.Contract, Method: c.Method, Args: c.Args, GasLimit: c.GasLimit}
	fee, e := p.Quote(t)
	if e != nil {
		return Tx{}, e
	}
	t.Fee = fee
	return t, nil
}

// Contract is the gateway snapshot at At. ABI and Source are checked against
// the metadata returned by that gateway, not an independent consensus proof.
type Contract struct {
	Shard  uint64 `json:"-"`
	At     string
	Height uint64
	Meta   q.Source `json:"contract"`
	ABI    json.RawMessage
	Source []byte
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func (c Contract) Function(name string) (abi.Function, error) {
	var a struct {
		Version   int
		Functions []abi.Function
	}
	if c.Meta.Status != "Active" || digest(c.ABI) != c.Meta.ABIHash || json.Unmarshal(c.ABI, &a) != nil || a.Version != 3 {
		return abi.Function{}, errors.New("active contract with matching ABI required")
	}
	for _, f := range a.Functions {
		if f.Name == name {
			if n := len(f.Outputs); n > 0 && f.Outputs[n-1].Type == "error" {
				f.Outputs = f.Outputs[:n-1]
			}
			return f, nil
		}
	}
	return abi.Function{}, fmt.Errorf("unknown method %q", name)
}
