package contract

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/lengzhao/pluginkit"
	capartifact "github.com/lengzhao/vm/cap/artifact"
	vmcontract "github.com/lengzhao/vm/cap/contract"
	capdeployment "github.com/lengzhao/vm/cap/deployment"
	caphost "github.com/lengzhao/vm/cap/host"
	capprotocol "github.com/lengzhao/vm/cap/protocol"
	integrity "github.com/lengzhao/vm/plugins/artifact"
	"github.com/lengzhao/vm/plugins/deployment"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/core"
)

// Chain state layout. Everything under Prefix belongs to this runtime.
const (
	Prefix         = "contract/"
	codePrefix     = Prefix + "code/"   // manifest SHA-256 -> canonical package
	contractPrefix = Prefix + "deploy/" // address -> canonical deployment record
	statePrefix    = Prefix + "state/"  // address "/" key -> contract value
)

const (
	codePlugin    = "contract/vm/code"
	packageMagic  = "contract-artifact-v1\x00"
	MaxPackage    = 32 << 20
	maxMetadata   = 4 << 20
	maxCacheEntry = 1024
)

var (
	// ErrRejected is capcontract.ErrRejected.
	ErrRejected = capcontract.ErrRejected
	// ErrNotDeployed reports that no contract is bound to an address.
	ErrNotDeployed = errors.New("contract: contract not deployed")
)

func init() { pluginkit.Register(codePlugin, newCodeStore) }

// codeStore resolves contracts from the journal bound to the current call and
// keeps a digest-verified executable cache. The cache is an optimization only.
type codeStore struct {
	dir string
	mu  sync.Mutex
	hot map[string]*capartifact.Artifact
}

func newCodeStore(c struct {
	Directory string `json:"directory"`
}) (*codeStore, error) {
	if c.Directory == "" || !filepath.IsAbs(c.Directory) {
		return nil, errors.New("contract: absolute cache directory required")
	}
	if err := os.MkdirAll(c.Directory, 0o755); err != nil {
		return nil, err
	}
	return &codeStore{dir: c.Directory, hot: map[string]*capartifact.Artifact{}}, nil
}

type stateKey struct{}

func withState(ctx context.Context, r capstate.Reader) context.Context {
	return context.WithValue(ctx, stateKey{}, r)
}

var _ vmcontract.ContractReader = (*codeStore)(nil)

// Get implements the vm contract reader over the call's journal, including
// nested cross-contract calls, which derive their context from the same call.
func (s *codeStore) Get(ctx context.Context, address string) (*vmcontract.Contract, error) {
	r, ok := ctx.Value(stateKey{}).(capstate.Reader)
	if !ok {
		return nil, errors.New("contract: no chain state bound to call")
	}
	raw, found, err := r.Get(ctx, contractPrefix+address)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, &capprotocol.ExecutionError{Code: capprotocol.CodeInvalidRequest, Message: "contract not deployed", Cause: ErrNotDeployed}
	}
	var record capdeployment.DeploymentRecord
	if err := wirecodec.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("contract: corrupt deployment record %s: %w", address, err)
	}
	a, err := s.artifact(ctx, r, record.ArtifactSHA256)
	if err != nil {
		return nil, err
	}
	return &vmcontract.Contract{Address: address, Deployment: &record, Artifact: a}, nil
}

// artifact returns the executable for a digest. A cache miss materializes the
// package from chain state; any digest mismatch is treated as corruption.
func (s *codeStore) artifact(ctx context.Context, r capstate.Reader, id string) (*capartifact.Artifact, error) {
	s.mu.Lock()
	a := s.hot[id]
	s.mu.Unlock()
	if a != nil {
		return a, nil
	}
	pkg, found, err := r.Get(ctx, codePrefix+id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("contract: code %s missing from chain state", id)
	}
	a, err = s.materialize(ctx, pkg)
	if err != nil {
		return nil, fmt.Errorf("contract: code %s: %w", id, err)
	}
	if a.ManifestSHA256 != id {
		return nil, fmt.Errorf("contract: code %s identity mismatch", id)
	}
	return a, nil
}

// materialize decodes a package, writes its executable under the cache by
// manifest digest and validates the result. Integrity errors are deterministic
// properties of the package bytes; filesystem errors are local faults.
func (s *codeStore) materialize(ctx context.Context, pkg []byte) (*capartifact.Artifact, error) {
	meta, code, err := splitPackage(pkg)
	if err != nil {
		return nil, err
	}
	var a capartifact.Artifact
	if err := wirecodec.Unmarshal(meta, &a); err != nil {
		return nil, fmt.Errorf("%w: artifact metadata: %v", ErrRejected, err)
	}
	if !validDigest(a.ManifestSHA256) {
		return nil, fmt.Errorf("%w: artifact manifest digest", ErrRejected)
	}
	if again, err := encodePackage(&a, code); err != nil || !bytes.Equal(again, pkg) {
		return nil, fmt.Errorf("%w: non-canonical package", ErrRejected)
	}
	dir := filepath.Join(s.dir, a.ManifestSHA256)
	path := filepath.Join(dir, "artifact")
	if have, err := os.ReadFile(path); err != nil || !bytes.Equal(have, code) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		tmp, err := os.CreateTemp(dir, ".artifact-")
		if err != nil {
			return nil, err
		}
		_, werr := tmp.Write(code)
		cerr := tmp.Close()
		if err := errors.Join(werr, cerr, os.Chmod(tmp.Name(), 0o755)); err != nil {
			_ = os.Remove(tmp.Name())
			return nil, err
		}
		if err := os.Rename(tmp.Name(), path); err != nil {
			_ = os.Remove(tmp.Name())
			return nil, err
		}
	}
	a.ExecutablePath = path
	if err := integrity.Validate(ctx, &a); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	s.mu.Lock()
	if len(s.hot) >= maxCacheEntry {
		clear(s.hot)
	}
	s.hot[a.ManifestSHA256] = &a
	s.mu.Unlock()
	return &a, nil
}

func validDigest(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// encodePackage is the canonical portable artifact: magic, metadata length,
// metadata CBOR (no local path, no compile time) and the Wasm module bytes.
func encodePackage(a *capartifact.Artifact, code []byte) ([]byte, error) {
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
		return nil, fmt.Errorf("%w: package too large", ErrRejected)
	}
	return out, nil
}

func splitPackage(pkg []byte) (meta, code []byte, err error) {
	if len(pkg) > MaxPackage || len(pkg) < len(packageMagic)+4 || string(pkg[:len(packageMagic)]) != packageMagic {
		return nil, nil, fmt.Errorf("%w: package header", ErrRejected)
	}
	rest := pkg[len(packageMagic):]
	n := binary.BigEndian.Uint32(rest)
	rest = rest[4:]
	if n == 0 || n > maxMetadata || int(n) >= len(rest) {
		return nil, nil, fmt.Errorf("%w: package metadata length", ErrRejected)
	}
	return rest[:n], rest[n:], nil
}

// PackageInfo describes a decoded package without touching chain state.
type PackageInfo struct {
	ID       string
	Artifact *capartifact.Artifact
}

// codeDomain is the fixed vm deployment input of every contract: with it
// deployment v1 hashes nothing but the package manifest digest, which commits
// to the Wasm module, ABI and gas profile. Chain, shard, deployer, nonce and
// initial state never enter an address.
var codeDomain = capdeployment.DeploymentInput{ChainID: "gochainkit/contract-code/v1", Sender: caphost.Address("code")}

// Deploy binds a package to its code address inside j. It is atomic on j: on
// any error j is unchanged. A second deployment of the same package on the
// same chain is rejected; there is no upgrade or code replacement. Errors
// wrapping ErrRejected are deterministic; others are local faults that must
// abort the enclosing block execution.
func (r *Runtime) Deploy(ctx context.Context, j capstate.Journal, pkg []byte) (core.ID, error) {
	if j == nil {
		return "", errors.New("contract: journal required")
	}
	a, err := r.code.materialize(ctx, pkg)
	if err != nil {
		return "", err
	}
	if err := r.validator.ValidateArtifact(ctx, a); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: %v", ErrRejected, err)
	}
	address, err := deployment.DeriveAddress(codeDomain, a.ManifestSHA256)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrRejected, err)
	}
	record := capdeployment.DeploymentRecord{Version: capdeployment.DeploymentVersion, Input: codeDomain, ArtifactSHA256: a.ManifestSHA256}
	if err := deployment.ValidateRecord(&vmcontract.Contract{Address: address, Deployment: &record, Artifact: a}); err != nil {
		return "", fmt.Errorf("%w: %v", ErrRejected, err)
	}
	if _, found, err := j.Get(ctx, contractPrefix+address); err != nil {
		return "", err
	} else if found {
		return "", fmt.Errorf("%w: code address %s already deployed", ErrRejected, address)
	}
	encoded, err := wirecodec.Marshal(record)
	if err != nil {
		return "", err
	}
	cp, err := j.Checkpoint(ctx)
	if err != nil {
		return "", err
	}
	err = func() error {
		existing, found, err := j.Get(ctx, codePrefix+a.ManifestSHA256)
		if err != nil {
			return err
		}
		if found && !bytes.Equal(existing, pkg) {
			return fmt.Errorf("contract: code %s differs in chain state", a.ManifestSHA256)
		}
		if !found {
			if err := j.Set(ctx, codePrefix+a.ManifestSHA256, bytes.Clone(pkg)); err != nil {
				return err
			}
		}
		return j.Set(ctx, contractPrefix+address, encoded)
	}()
	if err != nil {
		return "", errors.Join(err, j.Revert(ctx, cp))
	}
	return core.ID(address), j.Release(ctx, cp)
}

// Address returns the code address of pkg without touching chain state. It
// is the same on every chain, so wallets name a contract before deploying it.
func Address(pkg []byte) (core.ID, error) {
	meta, _, err := splitPackage(pkg)
	if err != nil {
		return "", err
	}
	var a capartifact.Artifact
	if err := wirecodec.Unmarshal(meta, &a); err != nil || !validDigest(a.ManifestSHA256) {
		return "", fmt.Errorf("%w: artifact metadata", ErrRejected)
	}
	address, err := deployment.DeriveAddress(codeDomain, a.ManifestSHA256)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrRejected, err)
	}
	return core.ID(address), nil
}

// Inspect decodes and verifies a package offline (tooling and admission).
func (r *Runtime) Inspect(ctx context.Context, pkg []byte) (PackageInfo, error) {
	a, err := r.code.materialize(ctx, pkg)
	if err != nil {
		return PackageInfo{}, err
	}
	if err := r.validator.ValidateArtifact(ctx, a); err != nil {
		return PackageInfo{}, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	return PackageInfo{ID: a.ManifestSHA256, Artifact: a}, nil
}
