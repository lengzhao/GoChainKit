// source-worker runs once inside a disposable, offline container.
package main

import (
	"context"
	"github.com/lengzhao/GoChainKit/contract/compiler"
	cc "github.com/lengzhao/vm/cap/compiler"
	"io"
	"log"
	"os"
)

func main() {
	src, err := io.ReadAll(os.Stdin)
	if err != nil {
		log.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "build")
	if err != nil {
		log.Fatal(err)
	}
	pkg, _, err := compiler.CompileSource(context.Background(), string(src), dir, nil)
	if err != nil {
		switch code := cc.Classify(err); code {
		case cc.SourceSyntax, cc.SourceType, cc.SourcePolicy:
			pkg = []byte(code)
		default:
			log.Fatal(err)
		}
	}
	if _, err = os.Stdout.Write(pkg); err != nil {
		log.Fatal(err)
	}
}
