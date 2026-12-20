package contract

import (
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/contract/artifact"
	"github.com/lengzhao/GoChainKit/core"
)

const MaxInput = codec.MaxInput
const MaxPackage = artifact.MaxPackage

var ErrInput = codec.ErrInput

func EncodeCall(function string, args ...any) ([]byte, error) {
	return codec.EncodeCall(function, args...)
}
func DecodeOutput(output []byte, out any) error { return codec.DecodeOutput(output, out) }
func Address(pkg []byte) (core.ID, error)       { return artifact.Address(pkg) }
