package account

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"unicode/utf8"

	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/system"
)

const DefaultCompileWindow uint64 = 30

// DefaultSourceConfig is the protocol used by the account shard preset.
func DefaultSourceConfig(w uint64) SourceConfig {
	return SourceConfig{
		Compiler: sha256.Sum256([]byte("gck/source/compiler/v1")),
		Runtime:  sha256.Sum256([]byte("gck/source/runtime/v1")),
		Window:   &w, BaseGas: 100, ByteGas: 2, StoreByteGas: 1, CompileGas: 500, MaxSourceBytes: 8192,
		BlockCount: 2, BlockBytes: 16384,
		PendingCount: 16, PendingBytes: 131072,
		Work: 1, ABIBytes: 8192, DueWork: 2, DueABIBytes: 16384,
	}
}

// PublicationProfile exposes the signing parameters, excluding node limits.
func PublicationProfile(window uint64) *query.PublicationProfile {
	if window == 0 {
		return nil
	}
	c := DefaultSourceConfig(window)
	return &query.PublicationProfile{
		Compiler: c.Compiler, Runtime: c.Runtime, Window: window,
		BaseGas: c.BaseGas, ByteGas: c.ByteGas, StoreByteGas: c.StoreByteGas,
		CompileGas: c.CompileGas, MaxSourceBytes: c.MaxSourceBytes,
	}
}

// PublicationConfig accepts only the supported protocol. The settlement
// window is a network setting, not a locally chosen wallet default.
func PublicationConfig(p *query.PublicationProfile) (SourceConfig, error) {
	if p == nil || p.Window == 0 || *p != *PublicationProfile(p.Window) {
		return SourceConfig{}, errors.New("source publication disabled or unsupported protocol")
	}
	return DefaultSourceConfig(p.Window), nil
}

// SourceConfig pins one compiler/runtime pair per protocol. A nil config disables Publish.
// Work and ABI reserve the worst case per accepted attempt.
type SourceConfig struct {
	Compiler, Runtime                                                  [32]byte
	Window                                                             *uint64 `json:"window,omitempty"`
	EnableHeight, BaseGas, ByteGas, StoreByteGas, CompileGas           uint64
	MaxSourceBytes, BlockCount, BlockBytes, PendingCount, PendingBytes uint64
	Work, ABIBytes, DueWork, DueABIBytes                               uint64
}

func (s *SourceConfig) normalized() (*SourceConfig, error) {
	if s == nil {
		return nil, nil
	}
	c := *s
	d := DefaultCompileWindow
	if s.Window != nil {
		d = *s.Window
	}
	c.Window = &d
	if d == 0 || c.Compiler == [32]byte{} || c.Runtime == [32]byte{} ||
		c.MaxSourceBytes == 0 || c.MaxSourceBytes > MaxCodeBytes || c.BlockCount == 0 || c.PendingCount == 0 ||
		c.BlockBytes < c.MaxSourceBytes || c.PendingBytes < c.MaxSourceBytes ||
		c.Work == 0 || c.ABIBytes == 0 || c.DueWork < c.Work || c.DueABIBytes < c.ABIBytes ||
		c.BaseGas == 0 || !c.cost(c.MaxSourceBytes, math.MaxUint64, &Receipt{}) {
		return nil, errors.New("invalid source protocol")
	}
	return &c, nil
}
func (s *SourceConfig) validHeight(height uint64) bool {
	return height >= s.EnableHeight && height <= math.MaxUint64-*s.Window
}

// PublishGas returns the full intrinsic gas before applying the signed limit.
func (s SourceConfig) PublishGas(n uint64) (uint64, error) {
	var r Receipt
	if n == 0 || n > s.MaxSourceBytes || !s.cost(n, math.MaxUint64, &r) {
		return 0, errors.New("invalid source size or gas overflow")
	}
	return r.GasUsed, nil
}
func (s *SourceConfig) cost(n, limit uint64, r *Receipt) bool {
	return intrinsic(limit, r, [2]uint64{1, s.BaseGas}, [2]uint64{n, s.ByteGas}, [2]uint64{n, s.StoreByteGas}, [2]uint64{1, s.CompileGas})
}
func (s *SourceConfig) validate(raw []byte) error {
	p, err := DecodePublish(raw)
	if err != nil {
		return err
	}
	if s == nil || s.Compiler != p.Compiler || s.Runtime != p.Runtime || uint64(len(p.Source)) > s.MaxSourceBytes {
		return errors.New("unsupported source publication")
	}
	return nil
}

type Publication struct {
	_                 struct{} `cbor:",toarray"`
	Version           uint64
	Source            []byte
	Compiler, Runtime [32]byte
}

func (p Publication) Address() asset.Address {
	hash := sha256.Sum256(p.Source)
	raw, _ := wirecodec.Marshal([]any{"gck/source-contract/v1", hash, p.Compiler, p.Runtime})
	return sha256.Sum256(raw)
}
func (p Publication) valid() bool {
	return p.Version == 1 && len(p.Source) > 0 && len(p.Source) <= MaxCodeBytes && utf8.Valid(p.Source) && p.Compiler != [32]byte{} && p.Runtime != [32]byte{} && !system.Reserved(p.Address())
}
func DecodePublish(raw []byte) (Publication, error) {
	var p Publication
	if len(raw) > MaxContractTransactionBytes || wirecodec.Unmarshal(raw, &p) != nil || !p.valid() {
		return Publication{}, errors.New("invalid publish arguments")
	}
	return p, nil
}

// NewPublication validates the inputs that determine the contract address.
func NewPublication(source []byte, compiler, runtime [32]byte) (Publication, error) {
	p := Publication{Version: 1, Source: source, Compiler: compiler, Runtime: runtime}
	if !p.valid() {
		return Publication{}, errors.New("invalid publication")
	}
	return p, nil
}

func PublishCall(source []byte, compiler, runtime [32]byte, gas uint64) (Call, error) {
	p, err := NewPublication(source, compiler, runtime)
	if err != nil || gas == 0 {
		return Call{}, errors.New("invalid publish call")
	}
	raw, err := wirecodec.Marshal(p)
	return Call{Contract: system.ContractManager.Address(), Method: "Publish", Args: raw, GasLimit: gas}, err
}
func (t Transaction) IsPublish() bool {
	return t.Contract == system.ContractManager.Address() && t.Method == "Publish"
}

type SourceStatus uint64

const (
	Pending SourceStatus = iota
	Active
	Rejected
)

type SourceResult struct {
	Status                                   SourceStatus
	LinkedHash, ManifestHash, GasProfileHash [32]byte
	ABI                                      []byte
	Code                                     uint64
}

// Resolve must authenticate the exact attempt. Local failures return an error.
type SourceResolver interface {
	Resolve(context.Context, core.ID, uint64, SourceRecord) (SourceResult, error)
}
type SourceRecord struct {
	Publication
	TxID                core.ID
	Publisher           asset.Address
	Height, Window, Due uint64
	Result              SourceResult
}

func sourceKey(parts ...any) string      { raw, _ := wirecodec.Marshal(parts); return string(raw) }
func SourceKey(a asset.Address) string   { return sourceKey("source/v1", a) }
func DueKey(h uint64, id core.ID) string { return sourceKey("due/v1", h, id) }

func (r SourceRecord) Encode() ([]byte, error) {
	if !r.valid() || len(r.TxID) != sha256.Size || r.Window == 0 || r.Height > math.MaxUint64-r.Window || r.Due != r.Height+r.Window {
		return nil, errors.New("invalid source record")
	}
	v := r.Result
	result := []any{v.Status}
	switch v.Status {
	case Pending, Rejected:
		if v.LinkedHash != [32]byte{} || v.ManifestHash != [32]byte{} || v.GasProfileHash != [32]byte{} || v.ABI != nil || (v.Status == Pending) != (v.Code == 0) || v.Code > 3 {
			return nil, errors.New("invalid source rejection or pending fields")
		}
		if v.Status == Rejected {
			result = append(result, v.Code)
		}
	case Active:
		if v.Code != 0 || len(v.ABI) == 0 || v.LinkedHash == [32]byte{} || v.ManifestHash == [32]byte{} || v.GasProfileHash == [32]byte{} {
			return nil, errors.New("invalid active source")
		}
		result = append(result, v.LinkedHash, v.ABI, sha256.Sum256(v.ABI), v.ManifestHash, v.GasProfileHash)
	default:
		return nil, errors.New("invalid source outcome")
	}
	return wirecodec.Marshal([]any{r.Version, r.Source, sha256.Sum256(r.Source), r.Compiler, r.Runtime, r.TxID, r.Publisher, r.Height, r.Window, r.Due, result})
}

func DecodeSource(raw []byte) (SourceRecord, error) {
	var w struct {
		_                       struct{} `cbor:",toarray"`
		Version                 uint64
		Source                  []byte
		Hash, Compiler, Runtime [32]byte
		ID                      core.ID
		Publisher               asset.Address
		Height, Window, Due     uint64
		Result                  []any
	}
	if err := wirecodec.Unmarshal(raw, &w); err != nil {
		return SourceRecord{}, err
	}
	r := SourceRecord{Publication: Publication{Version: w.Version, Source: w.Source, Compiler: w.Compiler, Runtime: w.Runtime}, TxID: w.ID, Publisher: w.Publisher, Height: w.Height, Window: w.Window, Due: w.Due}
	v := w.Result
	if len(v) == 0 {
		return SourceRecord{}, errors.New("missing outcome")
	}
	status, _ := v[0].(uint64)
	r.Result.Status = SourceStatus(status)
	if len(v) == 2 {
		r.Result.Code, _ = v[1].(uint64)
	}
	if len(v) == 6 {
		for i, dst := range map[int]*[32]byte{1: &r.Result.LinkedHash, 4: &r.Result.ManifestHash, 5: &r.Result.GasProfileHash} {
			b, _ := v[i].([]byte)
			copy(dst[:], b)
		}
		r.Result.ABI, _ = v[2].([]byte)
	}
	// Rebuild all derived fields, including both hashes and the variant arity.
	encoded, err := r.Encode()
	if err != nil || !bytes.Equal(encoded, raw) {
		return SourceRecord{}, errors.New("invalid source state")
	}
	return r, nil
}
