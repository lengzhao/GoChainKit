// Package webauthn prepares native GoChainKit payments signed by the authenticator.
package webauthn

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/protocol"
	capasset "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/client/gateway"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/model/account"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	"github.com/lengzhao/WalletKit/passkey"
)

// PublicKey decodes a COSE ES256 payment key and checks the curve point.
func PublicKey(cose []byte) ([]byte, error) {
	var k struct {
		Type  int    `cbor:"1,keyasint"`
		Alg   int    `cbor:"3,keyasint"`
		Curve int    `cbor:"-1,keyasint"`
		X     []byte `cbor:"-2,keyasint"`
		Y     []byte `cbor:"-3,keyasint"`
	}
	if cbor.Unmarshal(cose, &k) != nil || k.Type != 2 || k.Alg != -7 || k.Curve != 1 || len(k.X) != 32 || len(k.Y) != 32 {
		return nil, errors.New("ES256 payment credential required")
	}
	pub := append(append([]byte{4}, k.X...), k.Y...)
	_, e := wallet.SPCAddress(pub)
	return pub, e
}

type Prepared struct {
	Payment wallet.SPCPayment
	Nonce   uint64
	Chain   string
}

// Preparation binds one draft to its payer, executing shard and next nonce.
type Preparation struct {
	Platform *query.Platform
	Tx       account.Transaction
	Balance  capasset.Amount
}

// PrepareAccount obtains fresh network and account data for one SPC ceremony.
func PrepareAccount(ctx context.Context, gw *gateway.Gateway, shard uint64, pub []byte) (Preparation, error) {
	if shard == 0 {
		return Preparation{}, errors.New("missing execution shard")
	}
	addr, e := wallet.SPCAddress(pub)
	if e != nil {
		return Preparation{}, e
	}
	platform, e := gw.SigningPlatform(ctx, shard)
	if e != nil {
		return Preparation{}, e
	}
	state, e := gw.Account(ctx, shard, addr)
	if e != nil {
		return Preparation{}, e
	}
	if state.Nonce == ^uint64(0) {
		return Preparation{}, errors.New("nonce exhausted")
	}
	return Preparation{Platform: platform, Balance: state.Balance, Tx: account.Transaction{Shard: account.ShardID(shard), Nonce: state.Nonce + 1, PublicKey: bytes.Clone(pub)}}, nil
}

// Freeze checks the display and balance against the exact quoted transaction.
// Transfers display principal; contracts display the full debit ceiling.
func (p Preparation) Freeze() (wallet.SPCPayment, error) {
	pay, err := wallet.PrepareSPCTransaction(p.Platform, p.Tx)
	if err != nil {
		return wallet.SPCPayment{}, err
	}
	t := pay.Transaction()
	principal := t.Allowance
	if t.IsTransfer() {
		principal, err = t.TransferAmount()
		if err != nil {
			return wallet.SPCPayment{}, err
		}
	}
	total, err := principal.Add(t.MaxFee)
	if err != nil || p.Balance.Less(total) {
		return wallet.SPCPayment{}, errors.New("insufficient balance including fee")
	}
	display := total
	if t.IsTransfer() {
		display = principal
	}
	if pay.Currency != "GCK" || pay.Value != display.Coins() {
		return wallet.SPCPayment{}, errors.New("incompatible SPC display")
	}
	return pay, nil
}

// PrepareTransfer uses only the executing shard for fees, nonce, balance and chain binding.
func PrepareTransfer(ctx context.Context, gw *gateway.Gateway, shard uint64, pub []byte, recipient, value string) (Prepared, error) {
	to, e := asset.ParseAddress(recipient)
	if e != nil || to == asset.AddressOf(pub) {
		return Prepared{}, errors.New("invalid recipient")
	}
	amount, e := capasset.ParseCoins(value)
	if e != nil || amount.IsZero() {
		return Prepared{}, errors.New("invalid amount")
	}
	prep, e := PrepareAccount(ctx, gw, shard, pub)
	if e != nil {
		return Prepared{}, e
	}
	prep.Tx.Call = account.TransferCall(to, amount)
	pay, e := prep.Freeze()
	if e != nil {
		return Prepared{}, e
	}
	return Prepared{Payment: pay, Nonce: prep.Tx.Nonce, Chain: fmt.Sprintf("%x", prep.Platform.ChainID(shard))}, nil
}
func stringID(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Finish validates the selected credential and completes the native chain proof.
func Finish(payment wallet.SPCPayment, id, credential []byte) (query.Signed, error) {
	var a struct {
		ID, RawID, Type string
		Response        struct{ AuthenticatorData, ClientDataJSON, Signature protocol.URLEncodedBase64 }
	}
	if len(id) == 0 || json.Unmarshal(credential, &a) != nil || a.Type != "public-key" || a.ID != stringID(id) || a.RawID != a.ID {
		return query.Signed{}, errors.New("wrong credential")
	}
	r := a.Response
	return payment.Finish(r.AuthenticatorData, r.ClientDataJSON, r.Signature)
}

// PaymentRequest builds the browser request for the localhost GCK payment profile.
func PaymentRequest(pay wallet.SPCPayment, id []byte) *passkey.PaymentRequest {
	return &passkey.PaymentRequest{
		CredentialIDs: []string{stringID(id)}, Challenge: stringID(pay.Challenge),
		RPID: "localhost", PayeeName: pay.PayeeName, Timeout: 90000,
		Instrument: passkey.PaymentInstrument{DisplayName: pay.InstrumentName, Icon: pay.InstrumentIcon, IconMustBeShown: true},
		Total:      passkey.PaymentAmount{Currency: pay.Currency, Value: pay.Value},
	}
}
