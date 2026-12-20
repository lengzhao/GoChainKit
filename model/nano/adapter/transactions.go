// Package nano adapts Nano state block encoding, account addresses and raw
// amounts without changing the protocol's field names or 30-decimal precision.
package nano

import (
	"bytes"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"golang.org/x/crypto/blake2b"
)

const (
	// AddressPrefix is the current account prefix; LegacyAddressPrefix is RaiBlocks.
	AddressPrefix       = "nano_"
	LegacyAddressPrefix = "xrb_"
	// NanoDecimals is the number of decimal places in one XNO: 1 XNO = 10^30 raw.
	NanoDecimals = 30
)

var addressEncoding = base32.NewEncoding("13456789abcdefghijkmnopqrstuwxyz")

// Config controls local resource bounds.
type Config struct {
	MaxTransactionBytes int `json:"maxTransactionBytes"`
}

// Transactions is immutable and safe for concurrent calls. Callers must not
// concurrently mutate blocks or input bytes. It owns no external resources.
type Transactions struct{ maxBytes int }

func New(c Config) (*Transactions, error) {
	if c.MaxTransactionBytes == 0 {
		c.MaxTransactionBytes = 1 << 20
	}
	if c.MaxTransactionBytes < 1 || c.MaxTransactionBytes > 4<<20 {
		return nil, fmt.Errorf("nano: transaction limit must be 1..4194304")
	}
	return &Transactions{maxBytes: c.MaxTransactionBytes}, nil
}

// Block is the native Nano state block. Balance is the new account balance in
// raw, held as a decimal string; floats cannot represent 30 decimals.
type Block struct {
	Type           string `json:"type"`
	Account        string `json:"account"`
	Previous       string `json:"previous"`
	Representative string `json:"representative"`
	Balance        string `json:"balance"`
	Link           string `json:"link"`
	Signature      string `json:"signature"`
	Work           string `json:"work"`
}

// Encode returns caller-owned canonical JSON bytes of a state block. Field
// shape and size are checked; this does not validate signatures or work.
func (s *Transactions) Encode(b *Block) ([]byte, error) {
	if b == nil {
		return nil, fmt.Errorf("nano: block required")
	}
	if err := validateBlock(b); err != nil {
		return nil, err
	}
	data, err := json.Marshal(b)
	if err != nil {
		return nil, fmt.Errorf("nano encode: %w", err)
	}
	if len(data) > s.maxBytes {
		return nil, fmt.Errorf("nano: transaction exceeds limit")
	}
	return data, nil
}

// Decode rejects unknown fields, noncanonical encodings and trailing bytes.
func (s *Transactions) Decode(data []byte) (*Block, error) {
	if len(data) == 0 || len(data) > s.maxBytes {
		return nil, fmt.Errorf("nano: invalid transaction size")
	}
	var b Block
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return nil, fmt.Errorf("nano decode: %w", err)
	}
	encoded, err := s.Encode(&b)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(data, encoded) {
		return nil, fmt.Errorf("nano: noncanonical transaction or trailing bytes")
	}
	return &b, nil
}

func validateBlock(b *Block) error {
	if b.Type != "state" {
		return fmt.Errorf("nano: state block required")
	}
	if _, err := AddressToPublicKey(b.Account); err != nil {
		return fmt.Errorf("nano: invalid account: %w", err)
	}
	if _, err := AddressToPublicKey(b.Representative); err != nil {
		return fmt.Errorf("nano: invalid representative: %w", err)
	}
	if !isHexBytes(b.Previous, 32) || !isHexBytes(b.Link, 32) {
		return fmt.Errorf("nano: previous and link must be 32-byte hashes")
	}
	if !isHexBytes(b.Signature, 64) {
		return fmt.Errorf("nano: invalid signature")
	}
	if !isHexBytes(b.Work, 8) {
		return fmt.Errorf("nano: invalid work")
	}
	if _, err := ParseRaw(b.Balance); err != nil {
		return err
	}
	return nil
}

func isHexBytes(s string, size int) bool {
	if len(s) != size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// ParseRaw parses a decimal raw amount as a big integer; floats are never used.
func ParseRaw(s string) (*big.Int, error) {
	if s == "" {
		return nil, fmt.Errorf("nano: invalid raw amount")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return nil, fmt.Errorf("nano: invalid raw amount")
		}
	}
	raw, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return nil, fmt.Errorf("nano: invalid raw amount")
	}
	return raw, nil
}

// AddressToPublicKey decodes a nano_ or xrb_ address and checks its checksum.
func AddressToPublicKey(address string) ([]byte, error) {
	var body string
	switch {
	case len(address) == 5+60 && strings.HasPrefix(address, AddressPrefix):
		body = address[5:]
	case len(address) == 4+60 && strings.HasPrefix(address, LegacyAddressPrefix):
		body = address[4:]
	default:
		return nil, fmt.Errorf("nano: invalid address")
	}
	if body[0] != '1' && body[0] != '3' {
		return nil, fmt.Errorf("nano: invalid address")
	}
	decoded, err := addressEncoding.DecodeString("1111" + body[:52])
	if err != nil || len(decoded) != 35 {
		return nil, fmt.Errorf("nano: invalid address")
	}
	publicKey := decoded[3:]
	checksum, err := addressChecksum(publicKey)
	if err != nil {
		return nil, err
	}
	if addressEncoding.EncodeToString(checksum) != body[52:] {
		return nil, fmt.Errorf("nano: address checksum mismatch")
	}
	return publicKey, nil
}

// PublicKeyToAddress returns the nano_ address of a 32-byte Ed25519 public key.
func PublicKeyToAddress(publicKey []byte) (string, error) {
	if len(publicKey) != 32 {
		return "", fmt.Errorf("nano: public key must be 32 bytes")
	}
	checksum, err := addressChecksum(publicKey)
	if err != nil {
		return "", err
	}
	encoded := addressEncoding.EncodeToString(append([]byte{0, 0, 0}, publicKey...))
	return AddressPrefix + encoded[4:] + addressEncoding.EncodeToString(checksum), nil
}

// addressChecksum is the reversed 5-byte BLAKE2b of the public key.
func addressChecksum(publicKey []byte) ([]byte, error) {
	h, err := blake2b.New(5, nil)
	if err != nil {
		return nil, err
	}
	_, _ = h.Write(publicKey)
	sum := h.Sum(nil)
	for i, j := 0, len(sum)-1; i < j; i, j = i+1, j-1 {
		sum[i], sum[j] = sum[j], sum[i]
	}
	return sum, nil
}
