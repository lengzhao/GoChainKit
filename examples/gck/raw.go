package main

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	query "github.com/lengzhao/GoChainKit/cap/query/account"
	abi "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	"github.com/lengzhao/GoChainKit/model/account"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	integrity "github.com/lengzhao/vm/artifact"
	capartifact "github.com/lengzhao/vm/cap/artifact"
)

var errRaw = errors.New("unverified local raw deployment")

// Admission only makes a transaction a candidate. Recheck confirmation on every preview.
func (s *server) rememberDeploy(tx query.Signed) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.deployments) == 8 {
		copy(s.deployments, s.deployments[1:])
		s.deployments = s.deployments[:7]
	}
	s.deployments = append(s.deployments, tx)
}

func (s *server) deployment(id string) query.Signed {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.deployments {
		if d.ID == id {
			return d
		}
	}
	return query.Signed{}
}

type rawSnapshot struct {
	shard           uint64
	genesis, anchor string
	sender          [32]byte
	call            account.Call
	function        abi.Function
}

type rawPackage struct {
	data      []byte
	functions []abi.Function
	anchor    string
	sender    [32]byte
	chain     string
}

func (s *server) verifiedPackage(ctx context.Context, p *query.Platform, pub []byte, q contractInput, target [32]byte) (*rawPackage, error) {
	d := s.deployment(q.RawDeployID)
	chain := p.ChainID(q.Shard)
	tx, e := wallet.DecodeSigned(d)
	if e != nil || len(chain) != 32 || d.Shard != q.Shard || !tx.IsDeploy() || !bytes.Equal(tx.PublicKey, pub) || tx.VerifySPC(chain) != nil {
		return nil, errRaw
	}
	wrapped, e := account.Wrap(tx, chain)
	if e != nil || hex.EncodeToString([]byte(wrapped.ID())) != d.ID {
		return nil, errRaw
	}
	st, e := s.gw.Transaction(ctx, d.ID, d.Shard)
	if e != nil || st.Status != "confirmed" || st.ID != d.ID || st.BlockID == "" {
		return nil, errRaw
	}
	r, e := s.gw.Receipt(ctx, d.ID, d.Shard)
	if e != nil || r.ID != d.ID || r.Shard != d.Shard || r.BlockID != st.BlockID || r.Index != st.Index {
		return nil, errRaw
	}
	receipt, e := account.DecodeReceipt(r.Data)
	if e != nil || receipt.Status != account.StatusSuccess || receipt.Contract != fmt.Sprintf("contract_%x", target) {
		return nil, errRaw
	}
	a, e := checkedPackage(ctx, tx.Args, target)
	if e != nil {
		return nil, e
	}
	data, e := json.Marshal(a.ABI)
	var spec struct {
		Version   int
		Functions []abi.Function
	}
	if e != nil || integrity.Digest(data) != a.Manifest.ABISHA256 || json.Unmarshal(data, &spec) != nil || spec.Version != 3 {
		return nil, errRaw
	}
	anchor := fmt.Sprintf("Deploy %s nonce %d success\nAnchor %q index %d\nPackage SHA256 %s\nManifest SHA256 %s\nWasm SHA256 %s\nABI SHA256 %s", d.ID, tx.Nonce, r.BlockID, r.Index, integrity.Digest(tx.Args), a.ManifestSHA256, a.Manifest.BinarySHA256, a.Manifest.ABISHA256)
	return &rawPackage{data, spec.Functions, anchor, tx.Sender(), string(chain)}, nil
}
func (s *server) rawCall(ctx context.Context, p *query.Platform, pub []byte, q contractInput, target [32]byte) (*rawSnapshot, error) {
	pkg, e := s.verifiedPackage(ctx, p, pub, q, target)
	if e != nil {
		return nil, e
	}
	var f abi.Function
	for _, fn := range pkg.functions {
		if fn.Name == q.Method {
			if f.Name != "" {
				return nil, errRaw
			}
			f = fn
		}
	}
	if f.Name == "" || f.View {
		return nil, errRaw
	}
	args, e := f.Encode(q.Params)
	if e != nil {
		return nil, e
	}
	return &rawSnapshot{shard: q.Shard, genesis: pkg.chain, sender: pkg.sender, anchor: pkg.anchor, function: f, call: account.Call{Contract: target, Method: f.Name, GasLimit: q.Gas, Args: args}}, nil
}

func checkedPackage(ctx context.Context, code []byte, target [32]byte) (*capartifact.Artifact, error) {
	if len(code) == 0 || len(code) > account.MaxCodeBytes {
		return nil, errRaw
	}
	input := bytes.NewReader(code)
	z := flate.NewReader(input)
	defer z.Close()
	pkg, e := io.ReadAll(io.LimitReader(z, account.MaxPackageBytes+1))
	if e != nil || len(pkg) > account.MaxPackageBytes || input.Len() != 0 {
		return nil, errRaw
	}
	meta, wasm, e := artifact.Split(pkg)
	var a capartifact.Artifact
	if e != nil || wirecodec.Unmarshal(meta, &a) != nil || a.ABI == nil || a.Manifest == nil {
		return nil, errRaw
	}
	again, e := artifact.Encode(&a, wasm)
	if e != nil || !bytes.Equal(pkg, again) {
		return nil, errRaw
	}
	id, e := artifact.Address(pkg)
	if e != nil {
		return nil, errRaw
	}
	address, e := account.ContractAddress(id)
	if e != nil || address != target || integrity.Digest(wasm) != a.Manifest.BinarySHA256 {
		return nil, errRaw
	}
	// VM validation requires a regular file with execute permission. Never run it.
	dir, e := os.MkdirTemp("", "gck-verify-")
	if e != nil {
		return nil, e
	}
	defer os.RemoveAll(dir)
	a.ExecutablePath = dir + "/module"
	if e = os.WriteFile(a.ExecutablePath, wasm, 0500); e != nil {
		return nil, e
	}
	if e = integrity.Validate(ctx, &a); e != nil {
		return nil, e
	}
	return &a, nil
}

func (r *rawSnapshot) review(p *query.Platform, tx account.Transaction) (string, error) {
	header, e := wallet.SPCHeader(tx)
	if e != nil || r.anchor == "" || r.shard != *tx.Shard || r.genesis != string(p.ChainID(r.shard)) || tx.Sender() != r.sender || tx.Contract != r.call.Contract || tx.Method != r.function.Name || tx.GasLimit != r.call.GasLimit || !bytes.Equal(tx.Args, r.call.Args) {
		return "", errRaw
	}
	details, e := wallet.ReviewArguments(r.function, tx.Args)
	if e != nil {
		return "", e
	}
	return "Write (raw)\n" + header + r.anchor + "\n" + details, nil
}
