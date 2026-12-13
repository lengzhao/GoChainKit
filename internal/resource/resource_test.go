package resource

import (
	"os"
	"runtime"
	"testing"
)

func TestFilesystem(t *testing.T) {
	u, ok := Filesystem(t.TempDir())
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		if ok {
			t.Fatal("unexpected support")
		}
		return
	}
	if !ok || u.Size == 0 || u.Available > u.Size {
		t.Fatalf("filesystem usage %+v %v", u, ok)
	}
	if _, ok = Filesystem("/nonexistent/gochainkit"); ok {
		t.Fatal("missing path reported")
	}
}

func TestOpenFiles(t *testing.T) {
	open, limit, ok := OpenFiles()
	if runtime.GOOS != "linux" {
		if ok {
			t.Fatal("unexpected support")
		}
		return
	}
	if !ok || open == 0 || limit == 0 {
		t.Fatalf("open %d limit %d ok %v", open, limit, ok)
	}
	f, e := os.Open(os.Args[0])
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	if more, _, _ := OpenFiles(); more <= open {
		t.Fatalf("descriptor not counted: %d then %d", open, more)
	}
}
