package accountwallet

import (
	"fmt"
	"github.com/lengzhao/GoChainKit/model/account"
	walletkit "github.com/lengzhao/WalletKit"
)

// ReviewSPCContract renders only fields from the final quoted transaction
// and the checked, anchored source snapshot.
func ReviewSPCContract(tx account.Transaction, c *Contract) (string, error) {
	header, e := SPCHeader(tx)
	if e != nil {
		return "", e
	}
	if v, ok := tx.Native(); ok {
		if c != nil {
			return "", walletkit.ErrUnauthorized
		}
		return reviewSystem(tx, v, header)
	}
	if tx.IsDeploy() {
		if len(tx.Args) == 0 || c != nil || !tx.Allowance.IsZero() {
			return "", walletkit.ErrUnauthorized
		}
		return "DEPLOY (raw code)\n" + header + fmt.Sprintf("Code %x", tx.Args), nil
	}
	kind := KindCall
	if tx.IsPublish() {
		if !tx.Allowance.IsZero() {
			return "", walletkit.ErrUnauthorized
		}
		kind = KindPublish
	}
	t := Tx{Kind: kind, Shard: tx.Shard, To: tx.Contract, Method: tx.Method, Args: tx.Args}
	reviewer, ok := t.operation().(contractReview)
	if !ok {
		return "", walletkit.ErrUnauthorized
	}
	return reviewer.review(t, c, header)
}

// SPCHeader describes the final quote. Callers must separately validate the contract and arguments.
func SPCHeader(tx account.Transaction) (string, error) {
	if tx.Shard == nil || *tx.Shard == 0 || tx.Nonce == 0 || tx.GasLimit == 0 || tx.MaxFee.IsZero() || len(tx.Signature) != 0 {
		return "", walletkit.ErrUnauthorized
	}
	total, e := tx.Allowance.Add(tx.MaxFee)
	if e != nil {
		return "", e
	}
	payload, e := tx.SigningPayload()
	if e != nil {
		return "", e
	}
	header := fmt.Sprintf("Shard %d\nAccount %x\nNonce %d\nTarget %x\nMethod %q\nGasLimit %d\nAllowance %s GCK\nMaxFee %s GCK\nMax debit %s GCK\nToken、NFT 和长期授权等状态变化不包含在 GCK 上限内。\nSigning SHA256 %s\nArgs SHA256 %s\n", *tx.Shard, tx.Sender(), tx.Nonce, tx.Contract, tx.Method, tx.GasLimit, tx.Allowance.Coins(), tx.MaxFee.Coins(), total.Coins(), digest(payload), digest(tx.Args))
	return header, nil
}
