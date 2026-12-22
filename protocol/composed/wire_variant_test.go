package composed

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/tests/wiretest"
)

func TestWireVariants(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		h                      Header
		extraHeader, extraBody string
	}{
		{"generic", Header{Version: 1, Height: 42, View: 3, Timeout: []byte{4}, Finality: []byte{5}}, "ChainID", "Signature"},
		{"shard", Header{Type: ShardBlockType, Version: ShardHeaderVersion, Height: 42, Producer: []byte{0, 0}, Consensus: []byte{9}}, "Binding", "Proof"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.h
			h.Binding = make([]byte, 32)
			block := Envelope{Header: h, Transactions: [][]byte{{1, 2}}, Proof: []byte{3}}
			for _, isBlock := range []bool{false, true} {
				var value, out any = h, new(Header)
				extra := tc.extraHeader
				if isBlock {
					value, out = block, new(Envelope)
					extra = tc.extraBody
				}
				raw, err := wirecodec.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err = wirecodec.Unmarshal(raw, out); err != nil {
					t.Fatal(err)
				}
				again, err := wirecodec.Marshal(out)
				if err != nil || !bytes.Equal(again, raw) {
					t.Fatalf("round trip block=%t: %v", isBlock, err)
				}
				// Keep the numeric height unchanged but use a longer CBOR integer.
				long := bytes.Replace(raw, []byte("Height\x18\x2a"), []byte("Height\x19\x00\x2a"), 1)
				if bytes.Equal(long, raw) {
					t.Fatal("missing height")
				}
				for name, bad := range map[string][]byte{
					"mixed":       wiretest.Edit(t, raw, []byte{}, extra),
					"unknown":     wiretest.Edit(t, raw, 1, "Other"),
					"long height": long,
					"trailing":    append(bytes.Clone(raw), 0),
				} {
					if err := wirecodec.Unmarshal(bad, out); err == nil {
						t.Errorf("accepted %s block=%t", name, isBlock)
					}
				}
			}
		})
	}
}

func TestWireReferenceAndShardIsolation(t *testing.T) {
	refs := [][]byte{make([]byte, 32)}
	e := Envelope{Header: Header{Version: 1}, References: refs}
	raw, err := wirecodec.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var got Envelope
	if err = wirecodec.Unmarshal(raw, &got); err != nil || len(got.References) != 1 || got.Transactions != nil {
		t.Fatal("reference body lost", err)
	}
	mixed, err := wirecodec.Marshal(genericEnvelope{Header: Header{Type: ShardBlockType, Version: ShardHeaderVersion}, References: refs})
	if err != nil {
		t.Fatal(err)
	}
	if wirecodec.Unmarshal(mixed, &got) == nil {
		t.Fatal("accepted shard with references")
	}
}

func TestBlockFormatV1(t *testing.T) {
	for _, kind := range []BlockType{GenericBlockType, ShardBlockType} {
		h := Header{Type: kind, Version: 1, Binding: make([]byte, 32)}
		raw, err := wirecodec.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		enc, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		var decoded Header
		if err = json.Unmarshal(enc, &decoded); err != nil || decoded.Type != kind || decoded.Version != 1 {
			t.Fatalf("json round trip: %v", err)
		}
		for key, bad := range map[string]int{"Type": 99, "Version": 2} {
			if wirecodec.Unmarshal(wiretest.Edit(t, raw, bad, key), &decoded) == nil {
				t.Fatalf("accepted invalid CBOR %s", key)
			}
			var fields map[string]any
			if err = json.Unmarshal(enc, &fields); err != nil {
				t.Fatal(err)
			}
			for _, value := range []any{bad, nil} {
				if value == nil {
					delete(fields, key)
				} else {
					fields[key] = value
				}
				data, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				if json.Unmarshal(data, &decoded) == nil {
					t.Fatalf("accepted invalid JSON %s=%v", key, value)
				}
			}
		}
	}
}
