// Package wirecodec defines the deterministic CBOR profile shared by internal
// protocols and persisted records. Opaque IDs stored in Go strings may contain
// arbitrary bytes, so string values use byte strings rather than UTF-8 text.
package wirecodec

import (
	"bytes"
	"errors"
	"github.com/fxamacker/cbor/v2"
)

var enc, dec = modes()

func modes() (cbor.EncMode, cbor.DecMode) {
	e := cbor.CoreDetEncOptions()
	e.TagsMd = cbor.TagsForbidden
	e.String = cbor.StringToByteString
	e.BinaryMarshaler = cbor.BinaryMarshalerNone
	encoder, err := e.EncMode()
	if err != nil {
		panic(err)
	}
	decoder, err := (cbor.DecOptions{
		DupMapKey:          cbor.DupMapKeyEnforcedAPF,
		IndefLength:        cbor.IndefLengthForbidden,
		TagsMd:             cbor.TagsForbidden,
		ByteStringToString: cbor.ByteStringToStringAllowed,
		BinaryUnmarshaler:  cbor.BinaryUnmarshalerNone,
		ExtraReturnErrors:  cbor.ExtraDecErrorUnknownField,
		MaxNestedLevels:    32, MaxArrayElements: 1 << 20, MaxMapPairs: 1 << 16,
	}).DecMode()
	if err != nil {
		panic(err)
	}
	return encoder, decoder
}

func Marshal(v any) ([]byte, error) { return enc.Marshal(v) }

// Unmarshal accepts exactly the representation produced by Marshal. Callers
// enforce their message size limits before decoding and discard output on error.
func Unmarshal(data []byte, out any) error {
	if err := dec.Unmarshal(data, out); err != nil {
		return err
	}
	canonical, err := enc.Marshal(out)
	if err != nil {
		return err
	}
	if !bytes.Equal(canonical, data) {
		return errors.New("noncanonical CBOR encoding")
	}
	return nil
}
