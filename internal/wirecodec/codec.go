// Package wirecodec defines the deterministic CBOR profile shared by internal
// protocols and persisted records. Opaque IDs stored in Go strings may contain
// arbitrary bytes, so string values use byte strings rather than UTF-8 text.
package wirecodec

import (
	"bytes"
	"errors"
	"reflect"

	"github.com/fxamacker/cbor/v2"
)

var enc = newEncoder()
var dec = NewDecoder(32)

func newEncoder() cbor.EncMode {
	e := cbor.CoreDetEncOptions()
	e.TagsMd = cbor.TagsForbidden
	e.String = cbor.StringToByteString
	e.BinaryMarshaler = cbor.BinaryMarshalerNone
	encoder, err := e.EncMode()
	if err != nil {
		panic(err)
	}
	return encoder
}

// Decoder applies the same canonical profile with a type-specific nesting budget.
type Decoder struct{ mode cbor.DecMode }

// NewDecoder constructs a reusable decoder. The limit is a protocol constant.
func NewDecoder(maxDepth int) Decoder {
	decoder, err := (cbor.DecOptions{
		DupMapKey:          cbor.DupMapKeyEnforcedAPF,
		IndefLength:        cbor.IndefLengthForbidden,
		TagsMd:             cbor.TagsForbidden,
		ByteStringToString: cbor.ByteStringToStringAllowed,
		BinaryUnmarshaler:  cbor.BinaryUnmarshalerNone,
		ExtraReturnErrors:  cbor.ExtraDecErrorUnknownField,
		MaxNestedLevels:    maxDepth, MaxArrayElements: 1 << 20, MaxMapPairs: 1 << 16,
	}).DecMode()
	if err != nil {
		panic(err)
	}
	return Decoder{decoder}
}

func Marshal(v any) ([]byte, error) { return enc.Marshal(v) }

// Unmarshal accepts exactly the representation produced by Marshal. Callers
// enforce their message size limits before decoding and discard output on error.
func Unmarshal(data []byte, out any) error {
	// Only explicit opt-ins can replace the outer canonical check. An
	// ordinary CBOR Unmarshaler need not check the original representation.
	if v, ok := out.(interface{ UnmarshalCanonicalCBOR([]byte) error }); ok {
		if rv := reflect.ValueOf(v); rv.Kind() == reflect.Pointer && !rv.IsNil() {
			return v.UnmarshalCanonicalCBOR(data)
		}
	}
	return dec.Unmarshal(data, out)
}

func (d Decoder) Unmarshal(data []byte, out any) error {
	if err := d.mode.Unmarshal(data, out); err != nil {
		return err
	}
	canonical, err := enc.Marshal(out)
	return checkCanonical(data, canonical, err)
}

// UnmarshalVariant parses a union of fields once and checks the bytes against
// the selected concrete variant. This also rejects keys from other variants.
func UnmarshalVariant[T interface{ MarshalCBOR() ([]byte, error) }](data []byte, fields any, out *T, build func() (T, error)) error {
	if err := dec.mode.Unmarshal(data, fields); err != nil {
		return err
	}
	v, err := build()
	if err != nil {
		return err
	}
	canonical, err := v.MarshalCBOR()
	if err := checkCanonical(data, canonical, err); err != nil {
		return err
	}
	*out = v
	return nil
}

func checkCanonical(data, canonical []byte, err error) error {
	if err != nil {
		return err
	}
	if !bytes.Equal(canonical, data) {
		return errors.New("noncanonical CBOR encoding")
	}
	return nil
}
