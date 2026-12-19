package asset

import "fmt"

// Amount and Shares have private fields. The wire representation is a CBOR
// byte string containing exactly 16 big-endian bytes (major type 2, length 16).
func (a Amount) MarshalCBOR() ([]byte, error) { return a.Append([]byte{0x50}), nil }
func (a *Amount) UnmarshalCBOR(b []byte) error {
	if len(b) != 1+AmountSize || b[0] != 0x50 {
		return fmt.Errorf("invalid uint128 encoding")
	}
	v, err := AmountFromBytes(b[1:])
	if err == nil {
		*a = v
	}
	return err
}
func (s Shares) MarshalCBOR() ([]byte, error)  { return s.v.MarshalCBOR() }
func (s *Shares) UnmarshalCBOR(b []byte) error { return s.v.UnmarshalCBOR(b) }
