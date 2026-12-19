package contract

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	binary "github.com/lengzhao/binary"
	capprotocol "github.com/lengzhao/vm/cap/protocol"
)

// MaxInput bounds an encoded call. The vm separately limits argument payloads.
const MaxInput = 128 << 10

// ErrInput reports a malformed or non-canonical call input.
var ErrInput = errors.New("contract: invalid call input")

// call is the canonical Request.Input: a function name and typed binary args.
type call struct {
	Function string              `json:"function"`
	Args     []capprotocol.Value `json:"args"`
}

// EncodeCall builds Request.Input. Args use fixed-width Go types matching the
// contract ABI (int64, uint64, string, []byte, structs, ...); a capprotocol.Value
// is passed through after validation.
func EncodeCall(function string, args ...any) ([]byte, error) {
	if function == "" {
		return nil, fmt.Errorf("%w: function required", ErrInput)
	}
	values, err := capprotocol.EncodeValues(args, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInput, err)
	}
	if values == nil {
		values = []capprotocol.Value{}
	}
	out, err := wirecodec.Marshal(call{function, values})
	if err != nil {
		return nil, err
	}
	if len(out) > MaxInput {
		return nil, fmt.Errorf("%w: too large", ErrInput)
	}
	return out, nil
}

// The call, argument list and Value use three containers. Each ABI struct
// adds a Schema, its Fields array and a Field before the next Schema.
// The terminal scalar needs only one Schema.
var callDecoder = wirecodec.NewDecoder(3 + 3*(binary.DefaultLimits().MaxDepth-1) + 1)

// decodeCall accepts exactly the bytes EncodeCall produces for the same call,
// so one call has one Input and therefore one transaction identity.
func decodeCall(input []byte) (call, error) {
	var c call
	if len(input) == 0 || len(input) > MaxInput {
		return c, ErrInput
	}
	if err := callDecoder.Unmarshal(input, &c); err != nil {
		return call{}, ErrInput
	}
	if c.Function == "" || c.Args == nil || capprotocol.ValidateValues(c.Args) != nil {
		return call{}, ErrInput
	}
	return c, nil
}

// DecodeOutput strictly decodes Result.Output into a fixed-width Go value.
func DecodeOutput(output []byte, out any) error {
	return binary.NewCodec(nil).Unmarshal(output, out)
}

// decodeValue strictly decodes v into out, which must point to a value of
// exactly v's type.
func decodeValue(v capprotocol.Value, out any) error {
	c := binary.NewCodec(nil)
	want, err := c.Schema(reflect.TypeOf(out).Elem())
	if err != nil {
		return err
	}
	if err := capprotocol.CheckType(v.Type, want); err != nil {
		return err
	}
	return c.Unmarshal(v.Data, out)
}
