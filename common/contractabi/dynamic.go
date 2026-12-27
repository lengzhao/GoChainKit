package contractabi

import (
	"encoding/json"
	"go/token"
	"reflect"
	"strconv"
	"unicode"
	"unicode/utf8"

	bin "github.com/lengzhao/binary"
)

type Parameter struct {
	Type   string
	Schema bin.Schema
}
type Function struct {
	Name            string
	View            bool
	Inputs, Outputs []Parameter
}

func View(raw []byte, name string) (Function, error) {
	var a struct {
		Version   int
		Functions []Function
	}
	if json.Unmarshal(raw, &a) != nil || a.Version != 3 {
		return Function{}, ErrInput
	}
	for _, f := range a.Functions {
		if f.Name == name && f.View {
			if n := len(f.Outputs); n > 0 && f.Outputs[n-1].Type == "error" {
				f.Outputs = f.Outputs[:n-1]
			}
			return f, nil
		}
	}
	return Function{}, ErrInput
}

// Only construct types from the chain-confirmed schema. Bound fixed arrays
// before allocating the type, including arrays of zero-sized elements.
func valueType(s bin.Schema) (reflect.Type, error) {
	switch s.Kind {
	case "slice", "array":
		e, err := valueType(*s.Elem)
		if err != nil {
			return nil, err
		}
		if s.Kind == "slice" {
			return reflect.SliceOf(e), nil
		}
		if s.Len > 65536 || uintptr(s.Len)*e.Size() > 1<<20 {
			return nil, ErrInput
		}
		return reflect.ArrayOf(int(s.Len), e), nil
	case "struct":
		fields := make([]reflect.StructField, len(s.Fields))
		seen := map[string]bool{}
		var size uintptr
		for i, f := range s.Fields {
			r, _ := utf8.DecodeRuneInString(f.Name)
			if !token.IsIdentifier(f.Name) || !unicode.IsUpper(r) || seen[f.Name] {
				return nil, ErrInput
			}
			seen[f.Name] = true
			t, err := valueType(f.Type)
			if err != nil {
				return nil, err
			}
			size += t.Size() + 8
			if size > 1<<20 {
				return nil, ErrInput
			}
			fields[i] = reflect.StructField{Name: f.Name, Type: t}
		}
		return reflect.StructOf(fields), nil
	}
	for _, v := range []any{true, "", int8(0), int16(0), int32(0), int64(0), uint8(0), uint16(0), uint32(0), uint64(0)} {
		if t := reflect.TypeOf(v); t.Kind().String() == s.Kind {
			return t, nil
		}
	}
	return nil, ErrInput
}
func (p Parameter) newValue() (reflect.Value, error) {
	if p.Schema.Kind == "" {
		p.Schema.Kind = p.Type
	}
	if err := bin.NewCodec(nil).CheckSchema(p.Schema); err != nil {
		return reflect.Value{}, err
	}
	t, err := valueType(p.Schema)
	if err != nil {
		return reflect.Value{}, err
	}
	return reflect.New(t), nil
}

func assign(v reflect.Value, raw json.RawMessage, budget *int) error {
	if len(raw) == 0 || string(raw) == "null" {
		return ErrInput
	}
	switch v.Kind() {
	case reflect.Struct:
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) != v.NumField() {
			return ErrInput
		}
		for i := 0; i < v.NumField(); i++ {
			if err := assign(v.Field(i), fields[v.Type().Field(i).Name], budget); err != nil {
				return err
			}
		}
		return nil
	case reflect.Array, reflect.Slice:
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			return json.Unmarshal(raw, v.Addr().Interface())
		}
		var a []json.RawMessage
		if json.Unmarshal(raw, &a) != nil {
			return ErrInput
		}
		*budget -= len(a) * (1 + int(v.Type().Elem().Size()))
		if *budget < 0 {
			return ErrInput
		}
		if v.Kind() == reflect.Slice {
			v.Set(reflect.MakeSlice(v.Type(), len(a), len(a)))
		}
		if len(a) != v.Len() {
			return ErrInput
		}
		for i, item := range a {
			if err := assign(v.Index(i), item, budget); err != nil {
				return err
			}
		}
		return nil
	case reflect.Int64, reflect.Uint64, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Uint8, reflect.Uint16, reflect.Uint32:
		if raw[0] == '"' {
			var n string
			if json.Unmarshal(raw, &n) != nil || len(n) == 0 || (n[0] != '-' && (n[0] < '0' || n[0] > '9')) {
				return ErrInput
			}
			raw = []byte(n)
		}
	}
	return json.Unmarshal(raw, v.Addr().Interface())
}
func (f Function) Encode(params []json.RawMessage) ([]byte, error) {
	if len(params) != len(f.Inputs) || len(params) > 256 {
		return nil, ErrInput
	}
	args := make([]any, len(params))
	budget := 1 << 20
	for i, p := range f.Inputs {
		v, err := p.newValue()
		if err != nil {
			return nil, err
		}
		budget -= int(v.Elem().Type().Size())
		if budget < 0 || assign(v.Elem(), params[i], &budget) != nil {
			return nil, ErrInput
		}
		args[i] = v.Elem().Interface()
	}
	return EncodeArgs(args...)
}
func display(v reflect.Value) any {
	switch v.Kind() {
	case reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10)
	case reflect.Struct:
		m := map[string]any{}
		for i := 0; i < v.NumField(); i++ {
			m[v.Type().Field(i).Name] = display(v.Field(i))
		}
		return m
	case reflect.Array, reflect.Slice:
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			return v.Bytes()
		}
		a := make([]any, v.Len())
		for i := range a {
			a[i] = display(v.Index(i))
		}
		return a
	}
	return v.Interface()
}
func (f Function) Decode(data []byte) (any, error) {
	if len(f.Outputs) == 0 && len(data) == 0 {
		return nil, nil
	}
	if len(f.Outputs) != 1 {
		return nil, ErrInput
	}
	v, err := f.Outputs[0].newValue()
	if err != nil {
		return nil, err
	}
	if err := DecodeOutput(data, v.Interface()); err != nil {
		return nil, err
	}
	return display(v.Elem()), nil
}
