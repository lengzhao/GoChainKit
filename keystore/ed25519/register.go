package ed25519

import (
	"github.com/lengzhao/pluginkit"
)

func newVerifier() (*Verifier, error) { return &Verifier{}, nil }
func init() {
	pluginkit.Register("keystore/ed25519/verifier", newVerifier)
}
