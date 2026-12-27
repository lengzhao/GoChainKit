package contractabi

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"
)

func TestDynamic(t *testing.T) {
	type item struct {
		Amount uint64
		Data   []byte
	}
	type batch struct {
		Items []item
		Delta int64
	}
	v := batch{[]item{{math.MaxUint64, []byte{1, 2}}}, math.MinInt64}
	want, err := EncodeArgs(v)
	if err != nil {
		t.Fatal(err)
	}
	args, err := DecodeArgs(want)
	if err != nil {
		t.Fatal(err)
	}
	p := Parameter{Schema: args.Args[0].Type}
	f := Function{Inputs: []Parameter{p}, Outputs: []Parameter{p}}
	const input = `{"Items":[{"Amount":"18446744073709551615","Data":"AQI="}],"Delta":"-9223372036854775808"}`
	got, err := f.Encode([]json.RawMessage{[]byte(input)})
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal(err, got)
	}
	out, err := f.Decode(args.Args[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out)
	got, err = f.Encode([]json.RawMessage{raw})
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal(err, string(raw))
	}
	for _, bad := range []string{`{"Items":[],"Delta":"-9223372036854775809"}`, `{"Items":[{"Amount":18446744073709551616,"Data":""}],"Delta":0}`, `{"Items":[],"Delta":1.5}`, `{"Items":[]}`, `null`} {
		if _, err = f.Encode([]json.RawMessage{[]byte(bad)}); err == nil {
			t.Fatal(bad)
		}
	}
}
