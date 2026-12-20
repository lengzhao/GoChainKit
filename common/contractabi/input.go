// Package contractabi encodes typed calls without loading the VM runtime.
package contractabi

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	binary "github.com/lengzhao/binary"
	capprotocol "github.com/lengzhao/vm/cap/protocol"
)

// MaxInput bounds an encoded call. The vm separately limits argument payloads.
const MaxInput = 128 << 10

// ErrInput reports a malformed or non-canonical call input.
var ErrInput = errors.New("contract: invalid call input")

// Call is the canonical Request.Input: a function name and typed binary args.
type Call struct {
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
	return encode(function, args)
}

// EncodeArgs builds the argument list of a signed account transaction.
func EncodeArgs(args ...any) ([]byte, error) { return encode("", args) }

func encode(function string, args []any) ([]byte, error) {
	values, err := capprotocol.EncodeValues(args, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInput, err)
	}
	if values == nil {
		values = []capprotocol.Value{}
	}
	var input any = values
	if function != "" {
		input = Call{function, values}
	}
	out, err := wirecodec.Marshal(input)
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

// DecodeCall accepts exactly the bytes EncodeCall produces for the same call,
// so one call has one Input and therefore one transaction identity.
func DecodeCall(input []byte) (Call, error) {
	var c Call
	if len(input) == 0 || len(input) > MaxInput {
		return c, ErrInput
	}
	if err := callDecoder.Unmarshal(input, &c); err != nil {
		return Call{}, ErrInput
	}
	if c.Function == "" || c.Args == nil || capprotocol.ValidateValues(c.Args) != nil {
		return Call{}, ErrInput
	}
	return c, nil
}

// SplitCall extracts the transaction method and its canonical argument list.
func SplitCall(raw []byte) (string, []byte, error) {
	c, err := DecodeCall(raw)
	if err != nil {
		return "", nil, err
	}
	b, err := wirecodec.Marshal(c.Args)
	return c.Function, b, err
}
func DecodeArgs(raw []byte) (Call, error) {
	var c Call
	if len(raw) > MaxInput || callDecoder.Unmarshal(raw, &c.Args) != nil || c.Args == nil || capprotocol.ValidateValues(c.Args) != nil {
		return Call{}, ErrInput
	}
	return c, nil
}

func EncodeOutput(value any) ([]byte, error) {
	v, err := capprotocol.EncodeValues([]any{value}, nil)
	if err != nil {
		return nil, err
	}
	return v[0].Data, nil
}

// DecodeOutput strictly decodes Result.Output into a fixed-width Go value.
func DecodeOutput(output []byte, out any) error {
	return binary.NewCodec(nil).Unmarshal(output, out)
}

// DecodeValue strictly decodes v into out, which must point to a value of
// exactly v's type.
func DecodeValue(v capprotocol.Value, out any) error {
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

type Arguments []capprotocol.Value

func (a Arguments) Len() int { return len(a) }
func (a Arguments) Decode(i int, dst any) error {
	if i < 0 || i >= len(a) {
		return ErrInput
	}
	return DecodeValue(a[i], dst)
}
