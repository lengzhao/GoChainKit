// Package virtualauthn is a software WebAuthn authenticator for tests. It
// produces the same JSON a browser returns from navigator.credentials.
package virtualauthn

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
)

var b64 = base64.RawURLEncoding

// Authenticator holds one ES256 credential.
type Authenticator struct {
	RPID   string
	Origin string
	ID     []byte
	Key    *ecdsa.PrivateKey
	Count  uint32
	// NoUV clears the user-verified flag in responses.
	NoUV bool
}

func New(rpID, origin string) *Authenticator {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	id := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		panic(err)
	}
	return &Authenticator{RPID: rpID, Origin: origin, ID: id, Key: key}
}

func (a *Authenticator) flags(extra protocol.AuthenticatorFlags) byte {
	f := protocol.FlagUserPresent | extra
	if !a.NoUV {
		f |= protocol.FlagUserVerified
	}
	return byte(f)
}

func (a *Authenticator) authData(flags byte, attested []byte) []byte {
	rp := sha256.Sum256([]byte(a.RPID))
	out := append(rp[:], flags)
	out = binary.BigEndian.AppendUint32(out, a.Count)
	return append(out, attested...)
}

func (a *Authenticator) clientData(typ string, challenge []byte, extra map[string]any) []byte {
	m := map[string]any{"type": typ, "challenge": b64.EncodeToString(challenge), "origin": a.Origin, "crossOrigin": false}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func (a *Authenticator) sign(authData, clientData []byte) []byte {
	cd := sha256.Sum256(clientData)
	digest := sha256.Sum256(append(append([]byte(nil), authData...), cd[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.Key, digest[:])
	if err != nil {
		panic(err)
	}
	return sig
}

// Create answers navigator.credentials.create with "none" attestation.
func (a *Authenticator) Create(opts *protocol.CredentialCreation) []byte {
	raw, err := a.Key.PublicKey.Bytes() // 0x04 || X || Y
	if err != nil {
		panic(err)
	}
	x, y := raw[1:33], raw[33:]
	cose, err := webauthncbor.Marshal(map[int]any{1: 2, 3: int(webauthncose.AlgES256), -1: 1, -2: x, -3: y})
	if err != nil {
		panic(err)
	}
	attested := make([]byte, 16) // zero AAGUID
	attested = binary.BigEndian.AppendUint16(attested, uint16(len(a.ID)))
	attested = append(append(attested, a.ID...), cose...)
	authData := a.authData(a.flags(protocol.FlagAttestedCredentialData), attested)
	att, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": authData})
	if err != nil {
		panic(err)
	}
	return mustJSON(map[string]any{
		"id": b64.EncodeToString(a.ID), "rawId": b64.EncodeToString(a.ID), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(a.clientData("webauthn.create", opts.Response.Challenge, nil)),
			"attestationObject": b64.EncodeToString(att),
		},
	})
}

// Get answers navigator.credentials.get, incrementing the signature counter.
func (a *Authenticator) Get(opts *protocol.CredentialAssertion, userHandle []byte) []byte {
	return a.Assert("webauthn.get", opts.Response.Challenge, userHandle, nil)
}

// Assert returns an assertion whose client data has the given type and
// challenge plus the extra members (e.g. "payment" for Secure Payment
// Confirmation, whose type is "payment.get"), incrementing the counter.
func (a *Authenticator) Assert(typ string, challenge []byte, userHandle []byte, extra map[string]any) []byte {
	a.Count++
	authData := a.authData(a.flags(0), nil)
	cd := a.clientData(typ, challenge, extra)
	out := map[string]any{
		"id": b64.EncodeToString(a.ID), "rawId": b64.EncodeToString(a.ID), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(cd),
			"authenticatorData": b64.EncodeToString(authData),
			"signature":         b64.EncodeToString(a.sign(authData, cd)),
			"userHandle":        b64.EncodeToString(userHandle),
		},
	}
	if typ == "payment.get" {
		// Chrome returns an (empty) "payment" client extension output for
		// every SPC assertion although no WebAuthn extension was requested.
		out["clientExtensionResults"] = map[string]any{"payment": map[string]any{}}
	}
	return mustJSON(out)
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
