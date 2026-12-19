// Package wiretest mutates encoded struct fields for rejection tests.
package wiretest

import (
	"testing"

	"github.com/fxamacker/cbor/v2"
)

// Edit follows nested CBOR byte strings, preserving untouched field encodings.
// A nil value removes the final field.
func Edit(t testing.TB, data []byte, value any, path ...string) []byte {
	t.Helper()
	var fields map[string]cbor.RawMessage
	if err := cbor.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	key := path[0]
	if len(path) > 1 {
		var inner []byte
		if err := cbor.Unmarshal(fields[key], &inner); err != nil {
			t.Fatal(err)
		}
		value = Edit(t, inner, value, path[1:]...)
	}
	if value == nil {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing %s", key)
		}
		delete(fields, key)
	} else {
		raw, err := cbor.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		fields[key] = raw
	}
	enc, err := cbor.CoreDetEncOptions().EncMode()
	if err != nil {
		t.Fatal(err)
	}
	out, err := enc.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
