// Adapter signs GoChainKit account v1 transactions with WalletKit.
//
// It reuses GoChainKit itself rather than re-implementing it: the transaction
// type, canonical encoding, signing domain and transaction ID come from
// GoChainKit's model/account. Signatures can be produced by WalletKit's
// keystore signer and verified with the same ed25519/gck-domain-v1 verifier
// the nodes use.
//
// Every shard of a platform is an independent chain (account v1): one key
// holds an independent account on each, and every transaction names its
// executing chain explicitly in Transaction.Shard, which the signature covers
// together with the call, MaxFee and Nonce under that chain's ID:
//
//	Domain{Chain: ShardChainID(shard), Purpose: "account/tx", Version: "1"}
//
// The signing bytes handed to a walletkit.Signer (and, optionally, approved
// with a passkey) are an envelope of that domain and the canonical payload,
// so an authorization is bound to the executing chain as well as to the
// transaction.
package accountwallet

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	walletkit "github.com/lengzhao/WalletKit"
	gcked "github.com/lengzhao/WalletKit/keystore/ed25519"
)

// Account is a GoChainKit account: ChainID is PlatformChainID(platform),
// Address the hex account address, Key the Ed25519 public key. The same
// account exists on every shard of the platform.
type Account = walletkit.Account[ed25519.PublicKey]

// Adapter implements walletkit.Adapter for account v1 transactions on p.
type Adapter struct{ P *Platform }

var _ walletkit.Adapter[Tx, ed25519.PublicKey, []byte] = Adapter{}

// prepare checks t for a and returns its domain and canonical payload: the
// exact bytes GoChainKit signs and nodes verify.
func (ad Adapter) prepare(a Account, t Tx) (signcap.Domain, []byte, error) {
	p := ad.P
	if err := p.Check(); err != nil {
		return signcap.Domain{}, nil, err
	}
	if a.ChainID != p.ChainID() {
		return signcap.Domain{}, nil, fmt.Errorf("gochainkit: account chain %q is not platform %q", a.ChainID, p.ChainID())
	}
	if len(a.Key) != ed25519.PublicKeySize || a.Address != Address(a.Key) {
		return signcap.Domain{}, nil, errors.New("gochainkit: account address does not match its key")
	}
	if t.PublicKey != nil && !bytes.Equal(t.PublicKey, a.Key) {
		return signcap.Domain{}, nil, errors.New("gochainkit: transaction key is not the account key")
	}
	shard, err := p.shard(t.Shard, "Shard")
	if err != nil {
		return signcap.Domain{}, nil, err
	}
	if t.DstShard != nil {
		if _, err := p.shard(t.DstShard, "DstShard"); err != nil {
			return signcap.Domain{}, nil, err
		}
	}
	if t.DstShard != nil && *t.DstShard != shard && !shardcap.Adjacent(shard, *t.DstShard) {
		return signcap.Domain{}, nil, errors.New("destination must be adjacent")
	}
	quote, err := p.quote(t, false)
	if err != nil {
		return signcap.Domain{}, nil, err
	}
	if t.Fee < quote {
		return signcap.Domain{}, nil, fmt.Errorf("gochainkit: fee %d below shard %d minimum %d", t.Fee, shard, quote)
	}
	chain, err := p.Chain(shard)
	if err != nil {
		return signcap.Domain{}, nil, err
	}
	t.PublicKey = a.Key
	payload, err := t.SigningPayload()
	if err != nil {
		return signcap.Domain{}, nil, fmt.Errorf("gochainkit: %w", err)
	}
	if payload == nil {
		return signcap.Domain{}, nil, errors.New("gochainkit: claims are unsigned")
	}
	return account.Domain(chain), payload, nil
}

// SigningBytes returns the envelope of the executing chain's domain and the
// canonical payload. A passkey approving these bytes approves the chain, the
// shards, the fee and the nonce.
func (ad Adapter) SigningBytes(a Account, t Tx) ([]byte, error) {
	if !t.IsTransfer() {
		return nil, fmt.Errorf("%w: use SignContract", walletkit.ErrUnauthorized)
	}
	d, payload, err := ad.prepare(a, t)
	if err != nil {
		return nil, err
	}
	return Envelope(d, payload), nil
}

// Verify checks sig the way a node does: ed25519/gck-domain-v1 under the
// executing chain's domain.
func (ad Adapter) Verify(a Account, t Tx, sig []byte) error {
	d, payload, err := ad.prepare(a, t)
	if err != nil {
		return err
	}
	return gcked.Verifier[core.ID]{}.Verify(context.Background(), signcap.PublicKey{Algorithm: account.KeyAlgorithm, Bytes: a.Key}, d, payload, sig)
}

const envelopePrefix = "walletkit/gochainkit/sign/v1\x00"

// Envelope is the signing bytes of payload under domain d: a fixed prefix
// and the chain, purpose, version and payload with uint64 length prefixes.
func Envelope(d signcap.Domain, payload []byte) []byte {
	b := []byte(envelopePrefix)
	for _, f := range [][]byte{[]byte(d.Chain), []byte(d.Purpose), []byte(d.Version), payload} {
		b = binary.BigEndian.AppendUint64(b, uint64(len(f)))
		b = append(b, f...)
	}
	return b
}

// DecodeEnvelope extracts the signing domain and canonical payload.
func DecodeEnvelope(b []byte) (signcap.Domain, []byte, error) {
	rest, ok := bytes.CutPrefix(b, []byte(envelopePrefix))
	if !ok {
		return signcap.Domain{}, nil, errors.New("gochainkit: not a signing envelope")
	}
	var f [4][]byte
	for i := range f {
		if len(rest) < 8 {
			return signcap.Domain{}, nil, errors.New("gochainkit: truncated signing envelope")
		}
		n := binary.BigEndian.Uint64(rest)
		rest = rest[8:]
		if n > uint64(len(rest)) {
			return signcap.Domain{}, nil, errors.New("gochainkit: truncated signing envelope")
		}
		f[i], rest = rest[:n], rest[n:]
	}
	if len(rest) != 0 {
		return signcap.Domain{}, nil, errors.New("gochainkit: trailing bytes in signing envelope")
	}
	return signcap.Domain{Chain: core.ID(f[0]), Purpose: string(f[1]), Version: string(f[2])}, f[3], nil
}

// Signed is a signed transaction ready for submission: Data is the canonical
// CBOR (base64) that nodes decode, ID the hex chain-bound transaction ID.
type Signed struct {
	ID       string  `json:"id"`
	Shard    uint64  `json:"shard"`
	DstShard *uint64 `json:"dstShard,omitempty"`
	Nonce    uint64  `json:"nonce"`
	Fee      uint64  `json:"fee"`
	Amount   uint64  `json:"amount,omitempty"`
	Data     string  `json:"data"`
}

// Seal attaches sig to t after verifying it and derives the transaction ID
// with GoChainKit's account.Wrap for the executing chain.
func (ad Adapter) Seal(a Account, t Tx, sig []byte) (Signed, error) {
	if err := ad.Verify(a, t, sig); err != nil {
		return Signed{}, fmt.Errorf("%w: %w", walletkit.ErrInvalidProof, err)
	}
	return ad.sealVerified(a, t, sig)
}

func (ad Adapter) sealVerified(a Account, t Tx, sig []byte) (Signed, error) {

	t.PublicKey, t.Signature = bytes.Clone(a.Key), bytes.Clone(sig)
	v, err := t.Transaction()
	if err != nil {
		return Signed{}, err
	}
	chain, err := ad.P.Chain(*t.Shard)
	if err != nil {
		return Signed{}, err
	}
	out, err := EncodeSigned(v, chain)
	if err != nil {
		return Signed{}, err
	}
	return Signed{ID: out.ID, Shard: out.Shard, DstShard: out.DstShard, Nonce: out.Nonce, Fee: t.Fee, Amount: t.Amount, Data: out.Data}, nil
}

// Sign signs t with signer through walletkit.Sign (prepare, sign, verify
// locally) and seals it. Wrap signer with passkey.Guard to require a passkey
// approval of these exact signing bytes.
func Sign(ctx context.Context, p *Platform, a Account, t Tx, signer walletkit.Signer[[]byte]) (Signed, error) {
	// Isolate all caller-owned mutable data before invoking an external signer.
	if p == nil {
		return Signed{}, walletkit.ErrUnauthorized
	}
	ad := Adapter{P: &Platform{Platform: p.Platform, Shards: slices.Clone(p.Shards)}}
	a.Key = bytes.Clone(a.Key)
	t.Args, t.PublicKey, t.Signature = bytes.Clone(t.Args), bytes.Clone(t.PublicKey), bytes.Clone(t.Signature)
	if t.Shard != nil {
		t.Shard = account.ShardID(*t.Shard)
	}
	if t.DstShard != nil {
		t.DstShard = account.ShardID(*t.DstShard)
	}
	sig, err := walletkit.Sign(ctx, ad, a, t, signer)
	if err != nil {
		return Signed{}, err
	}
	return ad.sealVerified(a, t, sig)
}

func transactionID(p *Platform, shard uint64, v account.Transaction) (string, error) {
	chain, err := p.Chain(shard)
	if err != nil {
		return "", err
	}
	w, err := account.Wrap(v, chain)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString([]byte(w.ID())), nil
}

// Resolve checks the submitted shard and chain-bound ID against the wire
// transaction. It does not verify the signature or rely on display fields.
func (s Signed) Resolve(p *Platform) (Tx, error) {
	v, err := DecodeSigned(s.Submission())
	if err != nil {
		return Tx{}, err
	}
	id, err := transactionID(p, s.Shard, v)
	if err != nil {
		return Tx{}, err
	}
	if !strings.EqualFold(s.ID, id) {
		return Tx{}, errors.New("gochainkit: signed transaction ID mismatch")
	}
	return fromWire(v)
}

// Decode returns the transaction of a signed submission.
func (s Signed) Decode() (Tx, error) {
	t, err := decodeSignedData(s.Data, s.Shard)
	if err != nil {
		return Tx{}, err
	}
	return fromWire(t)
}

// Submission returns the chain client's wire submission.
func (s Signed) Submission() query.Signed {
	return query.Signed{ID: s.ID, Shard: s.Shard, Data: s.Data}
}
