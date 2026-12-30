package compiler

import (
	"crypto/sha256"
	"os"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/vm/cap/abi"
)

func TestPreviewV05(t *testing.T) {
	if abi.SchemaVersion != 3 {
		t.Skip("requires V05")
	}
	for name, want := range map[string]string{"counter": "4adb5f27db42f90cbc9b160fcb1d5a3ed519b22e7cf8d72ec03945235bb50bb3", "complex": "d425c7da94d1587fbadec763a0b320125f26c8c3738ee22d0c10639a9db67b4a", "rejected": ""} {
		src, err := os.ReadFile("testdata/" + name + ".contract")
		if err != nil {
			t.Fatal(err)
		}
		p, err := PreviewSource(src)
		if want == "" {
			if err == nil {
				t.Fatal("write accepted")
			}
			continue
		}
		if err != nil || p.ABISHA256 != want || p.LinkedSHA256 != p.SourceSHA256 {
			t.Fatalf("%s %v %s", name, err, p.ABISHA256)
		}
		h, a := sha256.Sum256(src), sha256.Sum256(p.ABI)
		result := []any{1, h[:], []byte(p.ABI), a[:], h[:], h[:]}
		for _, status := range []int{1, 0, 2} {
			result[0] = status
			raw, err := wirecodec.Marshal([]any{1, src, h[:], h[:], h[:], "0123456789abcdef0123456789abcdef", h[:], 2, 30, 32, result})
			if err != nil {
				t.Fatal(err)
			}
			got, err := ReadActive(raw)
			if status == 1 && (err != nil || got.ABISHA256 != want) {
				t.Fatal(err, got.ABISHA256)
			}
			if status != 1 && err == nil {
				t.Fatal("inactive export")
			}
		}
	}
}
func TestLinkedView(t *testing.T) {
	src := "package contract\nimport a \"" + AssetImport + "\"\n// Read docs\n//vm:view\nfunc Read() int64{return 1}\nfunc Pay() (string,error){return a.Collect(\"1\")}\n"
	if _, err := link(strings.Replace(src, "a.Collect", "a.//vm:view\nCollect", 1)); err == nil {
		t.Fatal("directive erased")
	}
	if abi.SchemaVersion != 3 {
		t.Skip("requires V05")
	}
	p, err := PreviewSource([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if p.SourceSHA256 == p.LinkedSHA256 || !strings.Contains(string(p.ABI), `"view":true,"description":"Read docs"`) {
		t.Fatal(string(p.ABI))
	}
}

func TestCompileV05(t *testing.T) {
	if abi.SchemaVersion != 3 {
		t.Skip("requires V05")
	}
	src, err := os.ReadFile("testdata/counter.contract")
	if err != nil {
		t.Fatal(err)
	}
	pkg, p, err := CompileSource(t.Context(), string(src), t.TempDir(), nil)
	if err != nil || len(pkg) == 0 || p.ABISHA256 != "4adb5f27db42f90cbc9b160fcb1d5a3ed519b22e7cf8d72ec03945235bb50bb3" {
		t.Fatal(err, p.ABISHA256)
	}
}
