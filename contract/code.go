package contract

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/lengzhao/GoChainKit/cap/capability"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
	capartifact "github.com/lengzhao/vm/cap/artifact"
	vmcontract "github.com/lengzhao/vm/cap/contract"
	capdeployment "github.com/lengzhao/vm/cap/deployment"
	capprotocol "github.com/lengzhao/vm/cap/protocol"
	integrity "github.com/lengzhao/vm/plugins/artifact"
	"github.com/lengzhao/vm/plugins/deployment"
)

// Chain state layout. Everything under Prefix belongs to this runtime.
const (
	Prefix         = "contract/"
	codePrefix     = Prefix + "code/"   // manifest SHA-256 -> canonical package
	contractPrefix = Prefix + "deploy/" // address -> canonical deployment record
	statePrefix    = Prefix + "state/"  // address "/" key -> contract value
)

const (
	maxCacheEntry = 1024
)

var (
	// ErrRejected is capcontract.ErrRejected.
	ErrRejected = capcontract.ErrRejected
	// ErrNotDeployed reports that no contract is bound to an address.
	ErrNotDeployed = errors.New("contract: contract not deployed")
)

// ArtifactMaterializer checks canonical package bytes and executable integrity.
// Malformed packages wrap ErrRejected. Local I/O failures must remain retryable.
type ArtifactMaterializer interface {
	Materialize(context.Context, []byte) (*capartifact.Artifact, error)
}

func materialize(ctx context.Context, m ArtifactMaterializer, pkg []byte) (*capartifact.Artifact, error) {
	a, err := m.Materialize(ctx, pkg)
	if err == nil && a == nil {
		return nil, errors.New("contract: materializer returned nil artifact")
	}
	return a, err
}

type MaterializerConfig struct {
	Directory string `json:"directory"`
}
type diskMaterializer struct{ dir string }

func init() {
	pluginkit.Register("contract/vm/materializer", NewMaterializer)
	pluginkit.Register("contract/vm/code", func(_ struct{}, d struct {
		Materializer ArtifactMaterializer `json:"materializer"`
	}) (vmcontract.ContractReader, error) {
		return NewReader(d.Materializer)
	})
}

type codeStore struct {
	materializer ArtifactMaterializer
	mu           sync.Mutex
	hot          map[string]*capartifact.Artifact
}

// NewReader resolves deployments and active source bindings against the journal
// of each call. Wrappers should pass the supplied context through unchanged.
func NewReader(m ArtifactMaterializer) (vmcontract.ContractReader, error) {
	if capability.IsNil(m) {
		return nil, errors.New("contract: materializer required")
	}
	return &codeStore{materializer: m, hot: map[string]*capartifact.Artifact{}}, nil
}

// NewMaterializer creates a local digest-verified executable cache.
func NewMaterializer(c MaterializerConfig) (ArtifactMaterializer, error) {
	if c.Directory == "" || !filepath.IsAbs(c.Directory) {
		return nil, errors.New("contract: absolute cache directory required")
	}
	if err := os.MkdirAll(c.Directory, 0o755); err != nil {
		return nil, err
	}
	return &diskMaterializer{dir: c.Directory}, nil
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
	if st, ok := ctx.Value(hostStackKey{}).(*hostStack); ok && st.source != nil {
		pkg, digest, found, err := st.source.SourcePackage(ctx, core.ID(address))
		if err != nil {
			st.fault = err
			return nil, err
		}
		if found {
			if pkg == nil {
				return nil, &capprotocol.ExecutionError{Code: capprotocol.CodeInvalidRequest, Message: "source inactive", Cause: ErrNotDeployed}
			}
			a, err := materialize(ctx, s.materializer, pkg)
			if err == nil && a.ManifestSHA256 != digest {
				err = errors.New("active source manifest mismatch")
			}
			if err != nil {
				st.fault = err
				return nil, err
			}
			if st.bound == nil {
				st.bound = make(map[string]string)
			}
			st.bound[address] = digest

			return &vmcontract.Contract{Address: address, Artifact: a}, nil
		}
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
	a, err = materialize(ctx, s.materializer, pkg)
	if err != nil {
		return nil, fmt.Errorf("contract: code %s: %w", id, err)
	}
	if a.ManifestSHA256 != id {
		return nil, fmt.Errorf("contract: code %s identity mismatch", id)
	}
	s.mu.Lock()
	if len(s.hot) >= maxCacheEntry {
		clear(s.hot)
	}
	s.hot[a.ManifestSHA256] = a
	s.mu.Unlock()
	return a, nil
}

// Materialize decodes a package, writes its executable under the cache by
// manifest digest and validates the result. Integrity errors are deterministic
// properties of the package bytes; filesystem errors are local faults.
func (s *diskMaterializer) Materialize(ctx context.Context, pkg []byte) (*capartifact.Artifact, error) {
	meta, code, err := artifact.Split(pkg)
	if err != nil {
		return nil, err
	}
	var a capartifact.Artifact
	if err := wirecodec.Unmarshal(meta, &a); err != nil {
		return nil, fmt.Errorf("%w: artifact metadata: %v", ErrRejected, err)
	}
	if !artifact.ValidDigest(a.ManifestSHA256) {
		return nil, fmt.Errorf("%w: artifact manifest digest", ErrRejected)
	}
	if again, err := artifact.Encode(&a, code); err != nil || !bytes.Equal(again, pkg) {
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
	return &a, nil
}

// PackageInfo describes a decoded package without touching chain state.
type PackageInfo struct {
	ID       string
	Artifact *capartifact.Artifact
}

// Deploy binds a package to its code address inside j. It is atomic on j: on
// any error j is unchanged. A second deployment of the same package on the
// same chain is rejected; there is no upgrade or code replacement. Errors
// wrapping ErrRejected are deterministic; others are local faults that must
// abort the enclosing block execution.
func (r *Runtime) Deploy(ctx context.Context, j capstate.Journal, pkg []byte) (core.ID, error) {
	if j == nil {
		return "", errors.New("contract: journal required")
	}
	a, err := materialize(ctx, r.materializer, pkg)
	if err != nil {
		return "", err
	}
	if err := r.validator.ValidateArtifact(ctx, a); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: %v", ErrRejected, err)
	}
	if a.ABI == nil {
		return "", fmt.Errorf("%w: missing ABI", ErrRejected)
	}
	var names []string
	for _, fn := range a.ABI.Functions {
		names = append(names, fn.Name)
	}
	if err := capcontract.CheckMethods(names); err != nil {
		return "", fmt.Errorf("%w: %v", ErrRejected, err)
	}
	address, err := deployment.DeriveAddress(artifact.CodeDomain(), a.ManifestSHA256)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrRejected, err)
	}
	record := capdeployment.DeploymentRecord{Version: capdeployment.DeploymentVersion, Input: artifact.CodeDomain(), ArtifactSHA256: a.ManifestSHA256}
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

// Inspect decodes and verifies a package offline (tooling and admission).
func (r *Runtime) Inspect(ctx context.Context, pkg []byte) (PackageInfo, error) {
	a, err := materialize(ctx, r.materializer, pkg)
	if err != nil {
		return PackageInfo{}, err
	}
	if err := r.validator.ValidateArtifact(ctx, a); err != nil {
		return PackageInfo{}, fmt.Errorf("%w: %v", ErrRejected, err)
	}
	return PackageInfo{ID: a.ManifestSHA256, Artifact: a}, nil
}

type sourceHost interface {
	SourceQuery() bool
	SourcePackage(context.Context, core.ID) (pkg []byte, digest string, found bool, err error)
}

// Only contracts authenticated by Get in this execution may use a source
// address. Legacy deployments retain the VM deployment-v1 derivation.
type chainBinding struct{}

func (chainBinding) ValidateContract(ctx context.Context, c *vmcontract.Contract) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c != nil && c.Deployment == nil && c.Artifact != nil {
		if st, ok := ctx.Value(hostStackKey{}).(*hostStack); ok && st.bound[c.Address] == c.ManifestSHA256 && c.ManifestSHA256 != "" {
			return nil
		}
	}
	return deployment.ValidateRecord(c)
}
func init() {
	pluginkit.Register("contract/vm/binding", func(struct{}) (vmcontract.ContractValidator, error) { return chainBinding{}, nil })
}
