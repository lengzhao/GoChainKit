package account

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/WalletKit/spc"
)

const spcOrigin = "http://localhost:18725"

func (t Transaction) validKeyShape() bool {
	return len(t.PublicKey) == ed25519.PublicKeySize || (len(t.PublicKey) == 65 && t.PublicKey[0] == 4 && (t.IsTransfer() || t.spcOperation() != ""))
}

type SPCAssertion = spc.Assertion
type SPCDisplay = spc.SPCDisplay

func (t Transaction) spcOperation() string {
	switch {
	case t.IsDeploy():
		return "DEPLOY"
	case t.IsPublish():
		return "PUBLISH"
	case !system.Reserved(t.Contract) || system.IsSystemAddress(t.Contract):
		return "CALL"
	}
	return ""
}

// SPC binds the complete unsigned transaction and the executing genesis ID.
func (t Transaction) SPC(chain core.ID) (SPCDisplay, error) {
	if chain == "" || t.Shard == nil || *t.Shard == 0 {
		return SPCDisplay{}, errors.New("invalid SPC shard")
	}
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), t.PublicKey); err != nil {
		return SPCDisplay{}, err
	}
	payload, err := t.SigningPayload()
	if err != nil {
		return SPCDisplay{}, err
	}
	if !t.IsTransfer() {
		op := t.spcOperation()
		if op == "" || t.MaxFee.IsZero() || (op != "CALL" && !t.Allowance.IsZero()) {
			return SPCDisplay{}, errors.New("invalid SPC contract or spending limit")
		}
		total, err := t.MaxFee.Add(t.Allowance)
		if err != nil {
			return SPCDisplay{}, err
		}
		domain, err := wirecodec.Marshal([][]byte{[]byte("gochainkit/account/spc/contract/v1"), []byte(chain), payload})
		if err != nil {
			return SPCDisplay{}, err
		}
		h := sha256.Sum256(domain)
		var payee string
		if op == "CALL" {
			payee = fmt.Sprintf("%s@%x", t.Method, t.Contract[:])
		} else {
			payee = fmt.Sprintf("%s %x", t.Method, sha256.Sum256(t.Args))
		}
		return SPCDisplay{Challenge: h[:], PayeeName: payee, Currency: "GCK", Value: total.Coins(), InstrumentName: fmt.Sprintf("GCK S%d Max debit", *t.Shard), InstrumentIcon: spcOrigin + "/icon.png"}, nil
	}
	call, err := t.decodeNative()
	if err != nil {
		return SPCDisplay{}, err
	}
	v := call.Args.(*system.Transfer)
	if v.Amount.IsZero() {
		return SPCDisplay{}, errors.New("SPC amount must be positive")
	}
	if _, err := v.Amount.Add(t.MaxFee); err != nil {
		return SPCDisplay{}, err
	}
	domain, err := wirecodec.Marshal([][]byte{[]byte("gochainkit/account/spc/gck18/v2"), []byte(chain), payload})
	if err != nil {
		return SPCDisplay{}, err
	}
	h := sha256.Sum256(domain)
	label := "GCK"
	if *t.Shard != 1 {
		label = fmt.Sprintf("GCK S%d", *t.Shard)
	}
	return SPCDisplay{Challenge: h[:], PayeeName: hex.EncodeToString(v.To[:]), Currency: "GCK", Value: v.Amount.Coins(), InstrumentName: label + " · fee " + t.MaxFee.Coins() + " GCK", InstrumentIcon: spcOrigin + "/icon.png"}, nil
}

// VerifySPC accepts ES256 assertions with no authenticator extensions or attested data.
func (t Transaction) VerifySPC(chain core.ID) error {
	d, err := t.SPC(chain)
	if err != nil {
		return err
	}
	var a SPCAssertion
	if len(t.Signature) > 16384 || wirecodec.Unmarshal(t.Signature, &a) != nil {
		return errors.New("invalid SPC envelope")
	}
	auth := a.AuthenticatorData
	rp := sha256.Sum256([]byte("localhost"))
	if len(auth) != 37 || !bytes.Equal(auth[:32], rp[:]) || (auth[32] != 5 && auth[32] != 13 && auth[32] != 29) {
		return errors.New("invalid SPC rpId or authenticator flags")
	}
	if !matchesSPC(d, a.ClientDataJSON) {
		return errors.New("invalid SPC client data or payment")
	}
	return a.VerifySignature(t.PublicKey)
}

func matchesSPC(d SPCDisplay, raw []byte) bool {
	var c struct {
		Type, Challenge, Origin, TopOrigin string
		CrossOrigin                        bool
		Payment                            struct {
			RPID, TopOrigin, PayeeName, PayeeOrigin string
			Total                                   struct{ Currency, Value string }
			Instrument                              struct {
				DisplayName, Icon string
				IconMustBeShown   *bool
			}
		}
	}
	if json.Unmarshal(raw, &c) != nil {
		return false
	}
	p := c.Payment
	return c.Type == "payment.get" && c.Challenge == base64.RawURLEncoding.EncodeToString(d.Challenge) &&
		c.Origin == spcOrigin && !c.CrossOrigin && (c.TopOrigin == "" || c.TopOrigin == spcOrigin) &&
		p.RPID == "localhost" && p.TopOrigin == spcOrigin && p.PayeeName == d.PayeeName && p.PayeeOrigin == "" &&
		p.Total.Currency == d.Currency && p.Total.Value == d.Value &&
		p.Instrument.DisplayName == d.InstrumentName && p.Instrument.Icon == d.InstrumentIcon && (p.Instrument.IconMustBeShown == nil || *p.Instrument.IconMustBeShown)
}
