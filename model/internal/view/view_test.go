package view

import (
	"context"
	"reflect"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

func TestViewReadThroughAndChanges(t *testing.T) {
	ctx := context.Background()
	base := core.NewMapState(map[string][]byte{"a": []byte("1"), "p/1": []byte("x"), "p/3": []byte("z")}, "")
	v := New(base)
	if value, ok, err := v.Get(ctx, "a"); err != nil || !ok || string(value) != "1" {
		t.Fatal(value, ok, err)
	}
	v.Set("p/2", []byte("y"))
	v.Delete("p/3")
	v.Delete("a")
	v.Set("a", []byte("again"))
	if ok, _ := v.Has(ctx, "p/3"); ok {
		t.Fatal("deleted key visible")
	}
	var keys []string
	v.Scan(ctx, "p/", func(k string, _ []byte) error { keys = append(keys, k); return nil })
	if !reflect.DeepEqual(keys, []string{"p/1", "p/2"}) {
		t.Fatal(keys)
	}
	w, d := v.Changes()
	if len(w) != 2 || string(w["a"]) != "again" || !reflect.DeepEqual(d, []string{"p/3"}) {
		t.Fatal(w, d)
	}
}
