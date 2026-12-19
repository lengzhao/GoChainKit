// Package artifact defines the portable contract package and its code address.
package artifact

import (
	"encoding/binary"
	"fmt"
	"strings"
	"time"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/wirecodec"
	capartifact "github.com/lengzhao/vm/cap/artifact"
	capdeployment "github.com/lengzhao/vm/cap/deployment"
	caphost "github.com/lengzhao/vm/cap/host"
	"github.com/lengzhao/vm/plugins/deployment"
)

const (
	packageMagic = "contract-artifact-v1\x00"
	MaxPackage   = 32 << 20
	maxMetadata  = 4 << 20
)

func ValidDigest(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// Encode is the canonical portable artifact: magic, metadata length,
// metadata CBOR (no local path, no compile time) and the Wasm module bytes.
func Encode(a *capartifact.Artifact, code []byte) ([]byte, error) {
	portable := *a
	portable.ExecutablePath = ""
	portable.CompileTime = time.Time{}
	meta, err := wirecodec.Marshal(&portable)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(packageMagic)+4+len(meta)+len(code))
	out = append(out, packageMagic...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(meta)))
	out = append(out, meta...)
	out = append(out, code...)
	if len(out) > MaxPackage || len(meta) > maxMetadata {
		return nil, fmt.Errorf("%w: package too large", capcontract.ErrRejected)
	}
	return out, nil
}

func Split(pkg []byte) (meta, code []byte, err error) {
	if len(pkg) > MaxPackage || len(pkg) < len(packageMagic)+4 || string(pkg[:len(packageMagic)]) != packageMagic {
		return nil, nil, fmt.Errorf("%w: package header", capcontract.ErrRejected)
	}
	rest := pkg[len(packageMagic):]
	n := binary.BigEndian.Uint32(rest)
	rest = rest[4:]
	if n == 0 || n > maxMetadata || int(n) >= len(rest) {
		return nil, nil, fmt.Errorf("%w: package metadata length", capcontract.ErrRejected)
	}
	return rest[:n], rest[n:], nil
}

// CodeDomain is the fixed vm deployment input of every contract: with it
// deployment v1 hashes nothing but the package manifest digest, which commits
// to the Wasm module, ABI and gas profile. Chain, shard, deployer, nonce and
// initial state never enter an address.
func CodeDomain() capdeployment.DeploymentInput {
	return capdeployment.DeploymentInput{ChainID: "gochainkit/contract-code/v1", Sender: caphost.Address("code")}
}

// Address returns the code address of pkg without touching chain state. It
// is the same on every chain, so wallets name a contract before deploying it.
func Address(pkg []byte) (core.ID, error) {
	meta, _, err := Split(pkg)
	if err != nil {
		return "", err
	}
	var a capartifact.Artifact
	if err := wirecodec.Unmarshal(meta, &a); err != nil || !ValidDigest(a.ManifestSHA256) {
		return "", fmt.Errorf("%w: artifact metadata", capcontract.ErrRejected)
	}
	address, err := deployment.DeriveAddress(CodeDomain(), a.ManifestSHA256)
	if err != nil {
		return "", fmt.Errorf("%w: %v", capcontract.ErrRejected, err)
	}
	return core.ID(address), nil
}
