package passkey

import (
	"encoding/hex"
	"fmt"
	"strconv"

	gck "github.com/lengzhao/GoChainKit/wallet/account"
	"github.com/lengzhao/WalletKit/passkey"
)

// Display configures how a transfer appears in a Secure Payment Confirmation
// dialog.
type Display struct {
	// Unit is the 3-letter code shown next to amounts. GoChainKit amounts
	// are integers in the platform's base unit and are shown unscaled, so
	// Unit must name that base unit, never a fiat currency.
	Unit string
	// Icon is the absolute URL of the instrument icon.
	Icon string
	// PayeeTail, when > 0, prefixes the instrument line with the last
	// PayeeTail hex characters of the recipient ("to …1a2b3c4d · …").
	// Some native dialogs truncate the payee line (macOS Chrome 159 cuts the
	// 64-character address); the tail gives the user a second place to check
	// the end of the address. It is an aid only: the payee line still carries
	// the full address, the signature binds the full address, and a tail is
	// cheap to grind (8 hex characters is 2^32 work), so pages must still
	// show the full address. Must be between 0 and 64.
	PayeeTail int
}

// PaymentIntent returns the passkey intent that approves t with SPC: the
// signing envelope (executing chain, shards, fee, nonce, amount, recipient),
// and the display the browser shows natively:
//
//   - payee: the full hex recipient address (64 characters, no nickname);
//   - total: the amount in base units, as Unit;
//   - instrument: executing → destination shard, fee and nonce, optionally
//     preceded by the recipient's last d.PayeeTail hex characters.
//
// The executing chain ID and signing domain are bound by the signature only.
// Contract deployment and calls cannot be shown unambiguously (code, input
// and gas are not payment fields) and are refused.
func PaymentIntent(ad gck.Adapter, a gck.Account, t gck.Tx, d Display) (passkey.Intent, error) {
	if !t.IsTransfer() {
		return passkey.Intent{}, fmt.Errorf("gochainkit: kind %d cannot be shown in a payment confirmation; only transfers can", t.Kind)
	}
	if d.PayeeTail < 0 || d.PayeeTail > 2*len(t.To) {
		return passkey.Intent{}, fmt.Errorf("gochainkit: payee tail %d must be between 0 and %d", d.PayeeTail, 2*len(t.To))
	}
	payload, err := ad.SigningBytes(a, t)
	if err != nil {
		return passkey.Intent{}, err
	}

	src := *t.Shard
	dst := src
	if t.DstShard != nil {
		dst = *t.DstShard
	}
	to := hex.EncodeToString(t.To[:])
	amount := strconv.FormatUint(t.Amount, 10)
	instrument := fmt.Sprintf("GoChainKit shard %d → shard %d · fee %d %s · nonce %d", src, dst, t.Fee, d.Unit, t.Nonce)
	if d.PayeeTail > 0 {
		instrument = fmt.Sprintf("to …%s · %s", to[len(to)-d.PayeeTail:], instrument)
	}
	return passkey.Intent{
		ChainID: a.ChainID,
		Account: a.Address,
		Payload: payload,
		Summary: fmt.Sprintf("Send %s %s from %s to %s; %s", amount, d.Unit, a.Address, to, instrument),
		Payment: &passkey.PaymentDisplay{
			PayeeName:      to,
			Currency:       d.Unit,
			Value:          amount,
			InstrumentName: instrument,
			InstrumentIcon: d.Icon,
		},
	}, nil
}
