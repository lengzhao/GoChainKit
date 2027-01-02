package compiler

import (
	"testing"

	cc "github.com/lengzhao/vm/cap/compiler"
)

func TestPackageState(t *testing.T) {
	const src = `package contract
import "github.com/lengzhao/vm/contractapi"
func Pay() (string,error){return contractapi.Collect("1")}
`
	for _, d := range []string{"var x int", "func init(){}"} {
		_, err := PreviewSource([]byte(src + d))
		if cc.Classify(err) != cc.SourcePolicy {
			t.Errorf("preview %s: %v", d, err)
		}
		_, _, err = CompileSource(t.Context(), src+d, t.TempDir(), nil)
		if cc.Classify(err) != cc.SourcePolicy {
			t.Errorf("compile %s: %v", d, err)
		}
		_, err = linkLibrary(`package contract; import "github.com/lengzhao/GoChainKit/contract/crosschain"; func ID()uint64{return crosschain.ShardID()}`, CrossChainImport, "crosschain", "package crosschain\n"+d+"\nfunc ShardID() uint64{return 0}")
		if cc.Classify(err) != cc.SourcePolicy {
			t.Errorf("library %s: %v", d, err)
		}
	}
	if _, _, err := CompileSource(t.Context(), src, t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestViewRejectsCollect(t *testing.T) {
	const src = `package contract
import "github.com/lengzhao/vm/contractapi"
//vm:view
func Pay() (string,error){return contractapi.Collect("1")}
`
	if _, err := PreviewSource([]byte(src)); err == nil {
		t.Fatal("preview accepted account mutation")
	}
	_, _, err := CompileSource(t.Context(), src, t.TempDir(), nil)
	if cc.Classify(err) != cc.SourcePolicy {
		t.Fatal(err)
	}
}
