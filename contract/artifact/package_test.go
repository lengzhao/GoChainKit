package artifact

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	capartifact "github.com/lengzhao/vm/cap/artifact"
)

func TestPortableAddress(t *testing.T) {
	a := &capartifact.Artifact{ManifestSHA256: strings.Repeat("ab", 32), ExecutablePath: "local"}
	pkg, err := Encode(a, []byte("module"))
	if err != nil {
		t.Fatal(err)
	}
	a.ExecutablePath = "other"
	other, err := Encode(a, []byte("module"))
	if err != nil || !bytes.Equal(pkg, other) {
		t.Fatal("package depends on local path", err)
	}
	if id, err := Address(pkg); err != nil || id == "" {
		t.Fatal(id, err)
	}
	for _, bad := range [][]byte{nil, pkg[:len(packageMagic)+4], pkg[:len(pkg)-len("module")]} {
		if _, err := Address(bad); !errors.Is(err, capcontract.ErrRejected) {
			t.Fatal("expected rejection", err)
		}
	}
}
