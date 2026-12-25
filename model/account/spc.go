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

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/system"
)

const spcOrigin = "http://localhost:18725"

func (t Transaction) validKeyShape() bool {
	return len(t.PublicKey) == ed25519.PublicKeySize || (len(t.PublicKey) == 65 && t.PublicKey[0] == 4 && t.IsTransfer())
}

type SPCAssertion struct{ AuthenticatorData, ClientDataJSON, Signature []byte }
type SPCDisplay struct {
	Challenge                                                  []byte
	PayeeName, Currency, Value, InstrumentName, InstrumentIcon string
}

// SPC binds the complete unsigned transfer and the executing genesis ID.
func (t Transaction) SPC(chain core.ID) (SPCDisplay, error) {
	if chain == "" || t.Shard == nil || *t.Shard != 1 || !t.IsTransfer() {
		return SPCDisplay{}, errors.New("SPC requires a shard-local transfer")
	}
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), t.PublicKey); err != nil {
		return SPCDisplay{}, err
	}
	payload, err := t.SigningPayload()
	if err != nil {
		return SPCDisplay{}, err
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
	return SPCDisplay{Challenge: h[:], PayeeName: hex.EncodeToString(v.To[:]), Currency: "GCK", Value: v.Amount.Coins(), InstrumentName: "C1 · fee " + t.MaxFee.Coins() + " GCK", InstrumentIcon: spcOrigin + "/icon.png"}, nil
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
	if !d.matches(a.ClientDataJSON) {
		return errors.New("invalid SPC client data or payment")
	}
	clientHash := sha256.Sum256(a.ClientDataJSON)
	digest := sha256.Sum256(append(bytes.Clone(auth), clientHash[:]...))
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), t.PublicKey)
	if err != nil || !ecdsa.VerifyASN1(key, digest[:], a.Signature) {
		return errors.New("invalid SPC signature")
	}
	return nil
}

func (d SPCDisplay) matches(raw []byte) bool {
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
