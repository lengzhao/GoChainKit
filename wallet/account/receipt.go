package accountwallet

import (
	"errors"
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/model/account"
)

// Receipt is a confirmed transaction's receipt on its executing shard.
type Receipt struct {
	ID       string           `json:"id"`
	Shard    uint64           `json:"shard"`
	BlockID  string           `json:"blockId"`
	Index    uint64           `json:"index,string"`
	Transfer bool             `json:"transfer,omitempty"`
	Contract *account.Receipt `json:"contract,omitempty"`
	// Outbound is the first-hop envelope a cross-shard transfer emitted on
	// its executing shard. It proves the debit and the message, not the
	// credit on the destination (that needs GoChainKit S6).
	Outbound *shardcap.Envelope `json:"outbound,omitempty"`
}

// CheckReceipt verifies that r is the receipt of s on its executing shard:
// same transaction ID and shard, in a block, and of the transaction's kind.
func CheckReceipt(s Signed, r Receipt) error {
	verify, err := s.ReceiptVerifier()
	if err != nil {
		return err
	}
	_, err = verify(r)
	return err
}

// ReceiptVerifier decodes the submission before any network wait. The returned
// function checks the eventual receipt against this exact transaction.
func (s Signed) ReceiptVerifier() (func(Receipt) (Receipt, error), error) {
	t, err := s.Decode()
	if err != nil {
		return nil, err
	}
	return func(r Receipt) (Receipt, error) {
		if err := checkReceipt(s, t, r); err != nil {
			return r, err
		}
		r.Transfer = t.Kind == KindTransfer
		return r, nil
	}, nil
}

func checkReceipt(s Signed, t Tx, r Receipt) error {
	switch {
	case r.ID != s.ID:
		return fmt.Errorf("gochainkit: receipt is for %s, not %s", r.ID, s.ID)
	case r.Shard != s.Shard:
		return fmt.Errorf("gochainkit: receipt from shard %d, transaction executes on %d", r.Shard, s.Shard)
	case r.BlockID == "":
		return errors.New("gochainkit: receipt without block")
	}
	op := t.operation()
	if op == nil {
		return errReceiptKind
	}
	return op.check(s, t, r)
}

var errReceiptKind = errors.New("gochainkit: receipt kind does not match the transaction")
