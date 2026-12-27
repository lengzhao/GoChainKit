package account

import (
	"context"
	"encoding/json"
	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
)

type Source struct {
	Address      string `json:"address"`
	Status       string `json:"status"`
	Published    uint64 `json:"published"`
	Window       uint64 `json:"window"`
	Due          uint64 `json:"due"`
	Publisher    string `json:"publisher"`
	Transaction  string `json:"transaction"`
	Compiler     string `json:"compiler"`
	Runtime      string `json:"runtime"`
	Code         uint64 `json:"code"`
	LinkedHash   string `json:"linkedHash,omitempty"`
	ManifestHash string `json:"manifestHash,omitempty"`
	GasHash      string `json:"gasHash,omitempty"`
	SourceHash   string `json:"sourceHash"`
	ABIHash      string `json:"abiHash,omitempty"`
	Raw          []byte `json:"-"`
	ABI          []byte `json:"-"`
}
type SourceReader interface {
	ReadSource(context.Context, core.StateReader, asset.Address) (Source, error)
	QueryView(context.Context, core.StateReader, model.ExecutionContext, Call, []json.RawMessage) (Receipt, any, error)
}
