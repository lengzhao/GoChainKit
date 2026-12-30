package accountclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"github.com/lengzhao/GoChainKit/cap/asset"
	q "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/model/account"
)

// ContractSnapshot holds the verified contents at one gateway anchor.
// Commitments bind the bytes to metadata, not to an independent consensus proof.
type ContractSnapshot struct {
	At     string
	Height uint64
	Meta   q.Source
	Source []byte
	ABI    json.RawMessage
}

// LoadContract reads through a shard-bound GET function. Only the first
// request may resolve the tip; all later reads must echo the same anchor.
func LoadContract(ctx context.Context, get func(context.Context, string, any) error, shard uint64, address asset.Address, at string) (ContractSnapshot, error) {
	var zero ContractSnapshot
	if shard == 0 {
		return zero, errors.New("contract shard required")
	}
	addr := hex.EncodeToString(address[:])
	type reply struct {
		At       string
		Height   uint64
		Shard    *uint64
		Contract q.Source
		Source   []byte
		ABI      json.RawMessage
	}
	read := func(suffix string) (reply, error) {
		var v reply
		path := "contracts/" + addr + suffix
		if at != "" {
			path += "?at=" + url.QueryEscape(at)
		}
		if err := get(ctx, path, &v); err != nil {
			return reply{}, err
		}
		anchor, err := hex.DecodeString(v.At)
		if err != nil || len(anchor) != 32 || at != "" && at != v.At || v.Contract.Address != addr || v.Shard != nil && *v.Shard != shard {
			return reply{}, errors.New("contract address, shard or anchor mismatch")
		}
		return v, nil
	}
	meta, err := read("")
	if err != nil {
		return zero, err
	}
	at = meta.At
	src, err := read("/source")
	if err != nil {
		return zero, fmt.Errorf("contract source: %w", err)
	}
	m := meta.Contract
	var compiler, runtime [32]byte
	if len(m.Compiler) != 64 || len(m.Runtime) != 64 {
		return zero, errors.New("invalid compiler or runtime size")
	}
	if _, err = hex.Decode(compiler[:], []byte(m.Compiler)); err != nil {
		return zero, errors.New("invalid compiler")
	}
	if _, err = hex.Decode(runtime[:], []byte(m.Runtime)); err != nil {
		return zero, errors.New("invalid runtime")
	}
	pub, err := account.NewPublication(src.Source, compiler, runtime)
	if err != nil || pub.Address() != address || fmt.Sprintf("%x", sha256.Sum256(src.Source)) != m.SourceHash {
		return zero, errors.New("source commitment mismatch")
	}
	out := ContractSnapshot{At: at, Height: meta.Height, Meta: m, Source: src.Source}
	if m.Status == "Active" {
		a, err := read("/abi")
		if err != nil {
			return zero, fmt.Errorf("contract ABI: %w", err)
		}
		if len(a.ABI) == 0 || fmt.Sprintf("%x", sha256.Sum256(a.ABI)) != m.ABIHash {
			return zero, errors.New("ABI commitment mismatch")
		}
		out.ABI = a.ABI
	}
	return out, nil
}
