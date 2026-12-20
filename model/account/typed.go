package account

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/system"
)

// TypedMethod registers a single value argument and result. Structs and
// arrays may be nested but cannot contain references to mutable Go objects.
func TypedMethod[A, R any](gas uint64, fn func(*GoContext, A) (R, error)) GoMethod {
	a, r := reflect.TypeFor[A](), reflect.TypeFor[R]()
	if fn == nil || !valueType(a) || !valueType(r) {
		return GoMethod{}
	}
	return GoMethod{Gas: gas, signature: abiType(a) + "->" + abiType(r), typed: func(g *GoContext, args capcontract.Arguments) (any, error) {
		var v A
		if args.Len() != 1 || args.Decode(0, &v) != nil {
			return nil, capcontract.ErrRejected
		}
		return fn(g, v)
	}}
}
func abiType(t reflect.Type) string {
	s := fmt.Sprintf("%q:%q:%s", t.PkgPath(), t.String(), t.Kind())
	switch t.Kind() {
	case reflect.Array:
		s += fmt.Sprintf("[%d]%s", t.Len(), abiType(t.Elem()))
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			s += fmt.Sprintf("{%q:%q:%t:%s}", f.Name, f.Tag, f.Anonymous, abiType(f.Type))
		}
	}
	return s
}
func valueType(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Array:
		return valueType(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if !valueType(t.Field(i).Type) {
				return false
			}
		}
		return true
	case reflect.Bool, reflect.String, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return true
	}
	return false
}

type directArgs []any

func (a directArgs) Len() int { return len(a) }
func (a directArgs) Decode(i int, dst any) error {
	if i < 0 || i >= len(a) || a[i] == nil {
		return capcontract.ErrRejected
	}
	v := reflect.ValueOf(a[i])
	out := reflect.ValueOf(dst).Elem()
	if v.Type() != out.Type() {
		return capcontract.ErrRejected
	}
	out.Set(v)
	return nil
}

// CallAs preserves value types between Go frames and uses the VM ABI only
// when the destination executes bytecode.
func CallAs[R any](g *GoContext, to asset.Address, method string, args ...any) (value R, err error) {
	h := g.host
	defer func() {
		if err != nil {
			h.failed = true
		}
	}()
	if !capcontract.ValidMethod(method) || g.used == g.gas {
		if g.used == g.gas {
			h.exhausted = true
		}
		return value, capcontract.ErrRejected
	}
	if system.Reserved(to) {
		v, used, e := h.goCall(g.ctx, g.address, to, method, directArgs(args), g.gas-g.used)
		if err = g.Charge(used); err != nil {
			return value, err
		}
		if e != nil {
			return value, e
		}
		ret, ok := v.(R)
		if !ok {
			return value, capcontract.ErrRejected
		}
		return ret, nil
	}
	if h.contracts.runtime == nil {
		return value, capcontract.ErrRejected
	}
	data, err := codec.EncodeArgs(args...)
	if err != nil {
		return value, err
	}
	res, err := h.contracts.runtime.Execute(g.ctx, capcontract.Request{Caller: ContractID(g.address), Contract: ContractID(to), Method: method, Input: data, Budget: g.gas - g.used}, h.contract())
	if err != nil {
		h.fault = err
		return value, err
	}
	if err = g.Charge(res.Used); err != nil {
		return value, err
	}
	if res.Status == capcontract.OutOfGas {
		h.exhausted = true
	}
	if res.Status != capcontract.Success {
		return value, capcontract.ErrRejected
	}
	err = codec.DecodeOutput(res.Output, &value)
	return value, err
}

func stringArgs(args capcontract.Arguments) ([]string, error) {
	v := make([]string, args.Len())
	for i := range v {
		if args.Decode(i, &v[i]) != nil {
			return nil, capcontract.ErrRejected
		}
	}
	return v, nil
}

func (g *GoContext) readSystem(method string, args capcontract.Arguments, indexed bool) (any, error) {
	var id uint64
	if indexed {
		if args.Len() != 1 || args.Decode(0, &id) != nil {
			return nil, capcontract.ErrRejected
		}
	} else if args.Len() != 0 {
		return nil, capcontract.ErrRejected
	}
	h := g.host
	v, used, err := h.contracts.directory.system.ReadMethod(g.ctx, h.state, g.address, method, id, g.gas)
	g.used = max(g.used, used)
	if system.IsReadGas(err) {
		h.exhausted = true
		return nil, capcontract.ErrRejected
	}
	if errors.Is(err, core.ErrNotFound) {
		return nil, capcontract.ErrRejected
	}
	if err != nil {
		h.fault = err
		return nil, err
	}
	// System views are returned as typed values to Go and canonical CBOR to VM.
	if _, ok := args.(directArgs); ok {
		return v, nil
	}
	return wirecodec.Marshal(v)
}
