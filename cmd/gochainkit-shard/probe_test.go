package main

import (
	"testing"

	"github.com/lengzhao/GoChainKit/shard"
)

func TestRotationUsesProducerIndex(t *testing.T) {
	members := []shard.Member{{ID: "a"}, {ID: "b"}}
	for _, b := range []header{{Height: 1, Producer: string([]byte{0, 0}), Signed: true}, {Height: 2, Empty: true}} {
		if _, ok := rotation(members, b); !ok {
			t.Fatal(b)
		}
	}
	if _, ok := rotation(members, header{Height: 2, Producer: string([]byte{0, 0}), Signed: true}); ok {
		t.Fatal("wrong producer accepted")
	}
}
