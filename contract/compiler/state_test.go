package compiler

import (
	cc "github.com/lengzhao/vm/cap/compiler"
	"testing"
)

func TestPackageState(t *testing.T) {
	const src = `package contract
import "github.com/lengzhao/GoChainKit/contract/asset"
func Pay() (string,error){return asset.Collect("1")}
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
		_, err = linkLibrary(src, AssetImport, "asset", "package asset\n"+d+"\nfunc Collect(){}")
		if cc.Classify(err) != cc.SourcePolicy {
			t.Errorf("library %s: %v", d, err)
		}
	}
	if _, _, err := CompileSource(t.Context(), src, t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestLinkedViewRejectsCollect(t *testing.T) {
	const src = `package contract
import "github.com/lengzhao/GoChainKit/contract/asset"
//vm:view
func Pay() (string,error){return asset.Collect("1")}
`
	if _, err := PreviewSource([]byte(src)); err == nil {
		t.Fatal("preview accepted linked effect")
	}
	_, _, err := CompileSource(t.Context(), src, t.TempDir(), nil)
	if cc.Classify(err) != cc.SourcePolicy {
		t.Fatal(err)
	}
}
