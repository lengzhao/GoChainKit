package compiler

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/lengzhao/vm/gosource"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/vm/cap/abi"
)

type Preview struct {
	Origin       string
	CompileSpec  string
	SourceSHA256 string
	LinkedSHA256 string
	ABISHA256    string
	ABI          json.RawMessage
}

func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

// PreviewSource performs ABI analysis only. No publication or activation is implied.
func PreviewSource(src []byte) (Preview, error) {
	if abi.SchemaVersion != 3 {
		return Preview{}, errors.New("preview requires VM ABI v3 (V05)")
	}
	if len(src) == 0 || !utf8.Valid(src) {
		return Preview{}, errors.New("expected nonempty UTF-8 source")
	}
	linked, err := link(string(src))
	if err != nil {
		return Preview{}, err
	}
	a, err := gosource.ExtractCallableABI([]byte(linked))
	if err != nil {
		return Preview{}, err
	}
	var names []string
	for _, fn := range a.Functions {
		names = append(names, fn.Name)
	}
	if err := capcontract.CheckMethods(names); err != nil {
		return Preview{}, err
	}
	return describe(src, linked, a)
}

func describe(src []byte, linked string, a *abi.ABI) (Preview, error) {
	if a.Version != 3 {
		return Preview{}, errors.New("expected ABI v3")
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return Preview{}, err
	}
	return Preview{"local-source", "local ABI v3 (unbound)", digest(src), digest([]byte(linked)), digest(raw), raw}, nil
}

// ReadActive reads an exported G01 value. The caller must authenticate the state anchor.
func ReadActive(data []byte) (Preview, error) {
	var record struct {
		_                                    struct{} `cbor:",toarray"`
		Version                              uint64
		Source, SourceHash, Compile, Runtime []byte
		Tx                                   string
		Publisher                            []byte
		Height, Delay, Activation            uint64
		Result                               struct {
			_                                struct{} `cbor:",toarray"`
			Status                           uint64
			Linked, ABI, Hash, Manifest, Gas []byte
		}
	}
	if err := wirecodec.Unmarshal(data, &record); err != nil {
		return Preview{}, err
	}
	r := record.Result
	if len(record.Tx) != 32 || record.Version != 1 || r.Status != 1 || len(record.Source) == 0 || !utf8.Valid(record.Source) || record.Delay == 0 || record.Activation <= record.Height || record.Activation-record.Height != record.Delay {
		return Preview{}, errors.New("expected G01 Active record")
	}
	for _, b := range [][]byte{record.Compile, record.Runtime, record.Publisher, r.Linked, r.Manifest, r.Gas} {
		if len(b) != 32 {
			return Preview{}, errors.New("invalid record field width")
		}
	}
	s, h := sha256.Sum256(record.Source), sha256.Sum256(r.ABI)
	if !bytes.Equal(s[:], record.SourceHash) || !bytes.Equal(h[:], r.Hash) {
		return Preview{}, errors.New("record digest mismatch")
	}
	var a abi.ABI
	if err := json.Unmarshal(r.ABI, &a); err != nil {
		return Preview{}, err
	}
	if a.Version != 3 {
		return Preview{}, errors.New("expected ABI v3")
	}
	if err := abi.ValidateCallable(&a); err != nil {
		return Preview{}, err
	}
	raw, err := json.Marshal(a)
	if err != nil || !bytes.Equal(raw, r.ABI) {
		return Preview{}, errors.New("noncanonical ABI")
	}
	return Preview{"offline-active-record", fmt.Sprintf("%x", record.Compile), digest(record.Source), fmt.Sprintf("%x", r.Linked), digest(raw), raw}, nil
}
