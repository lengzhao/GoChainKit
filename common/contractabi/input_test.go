package contractabi

import (
	"bytes"
	"errors"
	"reflect"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	binary "github.com/lengzhao/binary"
)

func TestCallSchemaDepth(t *testing.T) {
	limit := binary.DefaultLimits().MaxDepth
	typ := reflect.TypeOf(uint64(0))
	for depth := 1; depth <= limit+1; depth++ {
		arg := reflect.Zero(typ).Interface()
		raw, err := EncodeCall("F", arg)
		if depth > limit {
			if !errors.Is(err, ErrInput) {
				t.Fatalf("depth %d: expected invalid input, got %v", depth, err)
			}
			break
		}
		if err != nil {
			t.Fatalf("encode depth %d: %v", depth, err)
		}
		c, err := DecodeCall(raw)
		if err != nil {
			t.Fatalf("decode depth %d: %v", depth, err)
		}
		if c.Function != "F" || len(c.Args) != 1 {
			t.Fatalf("depth %d: wrong call", depth)
		}
		if err := DecodeValue(c.Args[0], reflect.New(typ).Interface()); err != nil {
			t.Fatalf("argument depth %d: %v", depth, err)
		}
		again, err := EncodeCall(c.Function, c.Args[0])
		if err != nil || !bytes.Equal(raw, again) {
			t.Fatalf("unstable call at depth %d: %v", depth, err)
		}
		if depth == limit {
			var ordinary Call
			if wirecodec.Unmarshal(raw, &ordinary) == nil {
				t.Fatal("ordinary decoder lost its nesting limit")
			}
			if _, err := DecodeCall(append(raw, 0)); !errors.Is(err, ErrInput) {
				t.Fatal("trailing byte accepted")
			}
		}
		typ = reflect.StructOf([]reflect.StructField{{Name: "X", Type: typ}})
	}
}
