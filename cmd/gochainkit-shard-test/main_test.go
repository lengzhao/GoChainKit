package main

import (
	"context"
	"testing"
)

func TestCommands(t *testing.T) {
	r := commands()
	names := []string{"probe", "bench", "modes", "isolation"}
	if len(r) != len(names) {
		t.Fatal(r.Usage())
	}
	for _, name := range names {
		if r[name] == nil {
			t.Fatal(name)
		}
	}
	if r.Run(context.Background(), []string{"unknown"}) == nil {
		t.Fatal("unknown command accepted")
	}
}
