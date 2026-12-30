package webauthn

import (
	"context"
	"crypto/rand"
	"errors"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/lengzhao/WalletKit/passkey"
)

// Credential is the existing gck.native.v1 public record. No private key or
// authentication state is persisted. Ownership is proven only by payment.get.
type Credential struct {
	Handle, ID, COSE []byte
	BackupEligible   bool
}

func (m Credential) PublicKey() ([]byte, error) {
	if len(m.Handle) != 32 || len(m.ID) == 0 {
		return nil, errors.New("invalid credential metadata")
	}
	return PublicKey(m.COSE)
}

// Registration owns one native SPC enrollment, with no separate login.
type Registration struct {
	service *passkey.Service
	id      string
	handle  []byte
}

func BeginRegistration(ctx context.Context) (*Registration, *protocol.CredentialCreation, error) {
	store := passkey.NewMemStore()
	svc, err := passkey.New(passkey.Config{RPID: "localhost", RPDisplayName: "GCK Explorer", RPOrigins: []string{"http://localhost:18725"}}, store)
	if err != nil {
		return nil, nil, err
	}
	handle := make([]byte, 32)
	rand.Read(handle)
	name := "GCK " + stringID(handle)[:10]
	store.PutUser(passkey.User{ID: handle, Name: name, DisplayName: name})
	id, o, err := svc.BeginPaymentRegistration(ctx, handle, nil)
	if err != nil {
		return nil, nil, err
	}
	o.Response.Parameters = []protocol.CredentialParameter{{Type: protocol.PublicKeyCredentialType, Algorithm: -7}}
	return &Registration{service: svc, id: id, handle: handle}, o, nil
}
func (r *Registration) ID() string { return r.id }
func (r *Registration) Finish(ctx context.Context, raw []byte) (Credential, error) {
	c, err := r.service.FinishRegistration(ctx, r.id, raw)
	if err != nil {
		return Credential{}, err
	}
	m := Credential{Handle: r.handle, ID: c.ID, COSE: c.PublicKey, BackupEligible: c.Flags.BackupEligible}
	if _, err = m.PublicKey(); err != nil {
		return Credential{}, err
	}
	return m, nil
}
