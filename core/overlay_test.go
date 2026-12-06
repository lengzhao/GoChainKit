package core

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func scanAll(t *testing.T, r StateReader, prefix string) [][2]string {
	t.Helper()
	var out [][2]string
	if err := r.Scan(context.Background(), []byte(prefix), func(k, v []byte) error {
		out = append(out, [2]string{string(k), string(v)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMapStateIsolatedAndOrdered(t *testing.T) {
	src := map[string][]byte{"b": []byte("2"), "a/2": []byte("y"), "a/1": []byte("x"), "c": nil}
	s := NewMapState(src, "root")
	src["a/1"][0] = 'z'
	src["d"] = []byte("late")
	if got := scanAll(t, s, ""); !reflect.DeepEqual(got, [][2]string{{"a/1", "x"}, {"a/2", "y"}, {"b", "2"}, {"c", ""}}) {
		t.Fatal(got)
	}
	if got := scanAll(t, s, "a/"); len(got) != 2 {
		t.Fatal(got)
	}
	if _, err := s.Get(context.Background(), []byte("d")); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.Get(context.Background(), []byte("c")); err != nil {
		t.Fatal("present empty value must not be ErrNotFound", err)
	}
	if s.Root() != "root" {
		t.Fatal(s.Root())
	}
	stop := errors.New("stop")
	n := 0
	if err := s.Scan(context.Background(), nil, func([]byte, []byte) error { n++; return stop }); err != stop || n != 1 {
		t.Fatal(err, n)
	}
}

// Overlay must read exactly like the materialized state, in order, for any prefix.
func TestOverlayMatchesMaterializedState(t *testing.T) {
	ctx := context.Background()
	base := NewMapState(map[string][]byte{"a": []byte("1"), "b": []byte("2"), "c": []byte("3"), "e": []byte("5")}, "r")
	writes := map[string][]byte{"b": []byte("B"), "d": []byte("4"), "f": nil, "0": []byte("z")}
	deletes := []string{"c", "missing"}
	o, err := NewOverlay(base, writes, deletes)
	if err != nil {
		t.Fatal(err)
	}
	writes["d"][0] = 'X' // caller mutation is not observed
	want, err := MaterializeState(ctx, base, map[string][]byte{"b": []byte("B"), "d": []byte("4"), "f": nil, "0": []byte("z")}, deletes)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadState(ctx, o)
	if err != nil || !reflect.DeepEqual(normalize(got), normalize(want)) {
		t.Fatal(got, want, err)
	}
	if order := scanAll(t, o, ""); !reflect.DeepEqual(order, [][2]string{{"0", "z"}, {"a", "1"}, {"b", "B"}, {"d", "4"}, {"e", "5"}, {"f", ""}}) {
		t.Fatal(order)
	}
	if _, err := o.Get(ctx, []byte("c")); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleted key visible", err)
	}
	if v, _ := o.Get(ctx, []byte("a")); string(v) != "1" {
		t.Fatal("base key hidden")
	}
	// Stacked overlays compose.
	o2, _ := NewOverlay(o, map[string][]byte{"c": []byte("again")}, []string{"a"})
	if order := scanAll(t, o2, ""); !reflect.DeepEqual(order, [][2]string{{"0", "z"}, {"b", "B"}, {"c", "again"}, {"d", "4"}, {"e", "5"}, {"f", ""}}) {
		t.Fatal(order)
	}
	w, d := o.Changes()
	if len(w) != 4 || !reflect.DeepEqual(d, []string{"c", "missing"}) {
		t.Fatal(w, d)
	}
	if _, err := NewOverlay(base, map[string][]byte{"x": nil}, []string{"x"}); err == nil {
		t.Fatal("write+delete accepted")
	}
	if _, err := NewOverlay(base, nil, []string{"x", "x"}); err == nil {
		t.Fatal("duplicate delete accepted")
	}
	if empty, _ := ReadState(ctx, nil); len(empty) != 0 {
		t.Fatal("nil reader not empty")
	}
}

func normalize(m map[string][]byte) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = string(v)
	}
	return out
}

func TestNetChanges(t *testing.T) {
	ctx := context.Background()
	base := NewMapState(map[string][]byte{"same": []byte("v"), "old": []byte("1"), "gone": []byte("x"), "empty": {}}, "")
	w, d, err := NetChanges(ctx, base, map[string][]byte{"same": []byte("v"), "old": []byte("2"), "new": nil, "empty": nil}, []string{"gone", "never"})
	if err != nil {
		t.Fatal(err)
	}
	if len(w) != 2 || string(w["old"]) != "2" || w["new"] != nil || !reflect.DeepEqual(d, []string{"gone"}) {
		t.Fatal(w, d)
	}
	if _, ok := w["new"]; !ok {
		t.Fatal("absent key written with nil value must be kept")
	}
	if w, d, _ := NetChanges(ctx, nil, map[string][]byte{"a": nil}, []string{"b"}); len(w) != 1 || d != nil {
		t.Fatal(w, d)
	}
}
