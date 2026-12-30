package account

import (
	"bytes"
	"strconv"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
)

// ReplacementKey scopes the nonce to its signing chain and sender.
func (t *transaction) ReplacementKey() string {
	return "account/v1/" + string(t.chain) + "/" + string(t.sender[:]) + "/" + strconv.FormatUint(t.value.Nonce, 10)
}

// FeeBump accepts a cap increase of at least ceil(old/10), minimum one
// unit. Compare by subtraction so that a 128-bit cap cannot wrap.
func FeeBump(old, next asset.Amount) bool {
	if !old.Less(next) {
		return false
	}
	delta, _ := next.Sub(old)
	ten, err := delta.MulUint64(10)
	return err != nil || !ten.Less(old)
}

// CanReplace is local admission policy only. Execution charges actual gas.
func (t *transaction) CanReplace(previous core.Transaction) bool {
	old, ok := previous.(*transaction)
	if !ok || old.chain != t.chain || !FeeBump(old.value.MaxFee, t.value.MaxFee) {
		return false
	}
	v := t.value
	v.MaxFee = old.value.MaxFee
	a, err := v.signingBytes()
	if err != nil {
		return false
	}
	b, err := old.value.signingBytes()
	return err == nil && bytes.Equal(a, b)
}
