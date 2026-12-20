package contract

import (
	"context"
	"fmt"
	"strings"

	"github.com/lengzhao/GoChainKit/core"
)

func ValidMethod(name string) bool {
	if len(name) == 0 || len(name) > 16 || name[0] < 'A' || name[0] > 'Z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') {
			return false
		}
	}
	return true
}

func CheckMethods(names []string) error {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if !ValidMethod(name) || seen[strings.ToLower(name)] {
			return fmt.Errorf("invalid or ambiguous method %q", name)
		}
		seen[strings.ToLower(name)] = true
	}
	return nil
}

// AssetAddress names the built-in ledger adapter inside the VM.
const AssetAddress = "asset"

// NativeHost is available to the trusted runner only. Caller is taken from
// the active VM frame and never supplied in guest arguments.
type NativeHost interface {
	EnterVM(core.ID) bool
	LeaveVM()
	NativeCall(ctx context.Context, caller core.ID, id byte, method string, args Arguments, budget uint64) (any, uint64, error)
}

// Arguments decodes only at ABI boundaries. In-process values are assigned directly.
type Arguments interface {
	Len() int
	Decode(index int, dst any) error
}
