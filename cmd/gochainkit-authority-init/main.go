// gochainkit-authority-init creates an operator-owned, single-authority development chain.
package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/lengzhao/GoChainKit/node/devnet/authority"
	"os"
	"time"
)

func main() {
	dir := flag.String("directory", "data/authority", "new directory (must not exist)")
	flag.Parse()
	path, e := authority.Initialize(context.Background(), *dir, time.Now().Unix())
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
	fmt.Println("Configuration:", path)
}
