package accountwallet

import (
	"fmt"

	walletkit "github.com/lengzhao/WalletKit"
)

// Review rebuilds the full contract summary and the exact envelope it describes.
func (ad Adapter) Review(a Account, t Tx, c *Contract) (string, []byte, error) {
	deny := walletkit.ErrUnauthorized
	if len(t.Signature) != 0 || t.Nonce == 0 {
		return "", nil, deny
	}
	d, p, err := ad.prepare(a, t)
	if err != nil {
		return "", nil, err
	}
	b := Envelope(d, p)
	sh, _ := ad.P.entry(*t.Shard)
	fee, _ := ad.P.quote(t, false)
	header := fmt.Sprintf("Network %q\nPlatform %s\nShard %d\nDomain %x / %s / %s\nAccount %s\nKey %x\nNonce %d\nTarget %x\nMethod %q\nAllowance %s\nGasLimit %d\nMinimumFee %d\nMaxFee %d\nSigning SHA256 %s\n", sh.Network, a.ChainID, *t.Shard, []byte(d.Chain), d.Purpose, d.Version, a.Address, []byte(a.Key), t.Nonce, t.To, t.Method, t.Allowance.String(), t.GasLimit, fee, t.Fee, digest(b))
	reviewer, ok := t.operation().(contractReview)
	if !ok {
		return "", nil, deny
	}
	text, err := reviewer.review(t, c, header)
	if err != nil {
		return "", nil, err
	}
	return text, b, nil
}
