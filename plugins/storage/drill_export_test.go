package storage

import (
	"fmt"
	"testing"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
)

// WriteLegacyCopy writes a copy of the started ledger s in an older on-disk
// format (2, 3 or 4) to dst. It exists only for tests, including the
// production drill (scripts/production-drill.sh), which needs a real old
// ledger to exercise `gochainkit-storage migrate`.
func WriteLegacyCopy(t *testing.T, s *KVStore, dst capstorage.Backend, format string) {
	t.Helper()
	switch format {
	case "2":
		downgrade(t, s, dst)
	case "3", "4":
		toLegacy(t, s, dst, format)
	default:
		t.Fatal(fmt.Sprintf("unsupported legacy format %q", format))
	}
}
