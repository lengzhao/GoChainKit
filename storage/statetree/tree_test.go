package statetree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

var ctx = context.Background()

func apply(t testing.TB, s MapStore, root NodeID, writes map[string][]byte, deletes ...string) NodeID {
	t.Helper()
	next, nodes, err := Apply(ctx, s, root, writes, deletes)
	if err != nil {
		t.Fatal(err)
	}
	s.Put(nodes)
	return next
}

func dump(t testing.TB, s Store, root NodeID, prefix string) [][2]string {
	t.Helper()
	var out [][2]string
	if err := Scan(ctx, s, root, []byte(prefix), func(k, v []byte) error {
		out = append(out, [2]string{string(k), string(v)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func modelDump(m map[string][]byte, prefix string) [][2]string {
	var keys []string
	for k := range m {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var out [][2]string
	for _, k := range keys {
		out = append(out, [2]string{k, string(m[k])})
	}
	return out
}

// Keys drawn from a small alphabet force shared prefixes, prefix-of-key
// cases, branch values and frequent split/merge.
func randKey(r *rand.Rand) string {
	alphabet := []byte{0x00, 0x01, 0x10, 0x11, 'a', 'b', 0xff}
	n := r.Intn(4)
	k := make([]byte, n)
	for i := range k {
		k[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(k)
}

func TestRandomAgainstMapModel(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		r := rand.New(rand.NewSource(seed))
		s := MapStore{}
		model := map[string][]byte{}
		root := EmptyRoot
		type version struct {
			root  NodeID
			state map[string][]byte
		}
		var history []version
		for step := 0; step < 60; step++ {
			writes := map[string][]byte{}
			var deletes []string
			for i := r.Intn(6); i >= 0; i-- {
				k := randKey(r)
				if _, w := writes[k]; w || contains(deletes, k) {
					continue
				}
				if r.Intn(3) == 0 {
					deletes = append(deletes, k)
				} else if r.Intn(5) == 0 {
					writes[k] = nil // present empty value
				} else {
					writes[k] = []byte(fmt.Sprint(r.Intn(1000)))
				}
			}
			root = apply(t, s, root, writes, deletes...)
			var err error
			if model, err = core.ApplyStateChanges(ctx, model, writes, deletes); err != nil {
				t.Fatal(err)
			}
			history = append(history, version{root, model})
			for _, prefix := range []string{"", "\x00", "\x01", "a", "\x10\x11", "\xff\xff"} {
				if got, want := dump(t, s, root, prefix), modelDump(model, prefix); !reflect.DeepEqual(got, want) {
					t.Fatalf("seed %d step %d prefix %q:\n got %q\nwant %q", seed, step, prefix, got, want)
				}
			}
			for i := 0; i < 5; i++ {
				k := randKey(r)
				v, ok, err := Get(ctx, s, root, []byte(k))
				want, wantOK := model[k]
				if err != nil || ok != wantOK || !bytes.Equal(v, want) {
					t.Fatalf("seed %d get %q = %q %v %v, want %q %v", seed, k, v, ok, err, want, wantOK)
				}
				if ok && v == nil {
					t.Fatal("present value returned as nil")
				}
			}
			if _, entries, err := Verify(ctx, s, root); err != nil || entries != len(model) {
				t.Fatalf("verify: %d entries, model %d: %v", entries, len(model), err)
			}
			// Canonical shape: rebuilding the same state from scratch, in one
			// batch, yields the same root.
			if fresh := apply(t, MapStore{}, EmptyRoot, model); fresh != root {
				t.Fatalf("seed %d step %d: root depends on history", seed, step)
			}
		}
		// Old versions stay readable and unchanged.
		for _, v := range history {
			if got := dump(t, s, v.root, ""); !reflect.DeepEqual(got, modelDump(v.state, "")) {
				t.Fatalf("seed %d: historical version changed", seed)
			}
		}
	}
}

func contains(list []string, k string) bool {
	for _, v := range list {
		if v == k {
			return true
		}
	}
	return false
}

func TestEmptyAndNoopApply(t *testing.T) {
	s := MapStore{}
	if root := apply(t, s, EmptyRoot, nil, "missing"); root != EmptyRoot {
		t.Fatal("deleting from empty tree changed root")
	}
	root := apply(t, s, EmptyRoot, map[string][]byte{"a": []byte("1"), "ab": []byte("2")})
	again, nodes, err := Apply(ctx, s, root, map[string][]byte{"a": []byte("1")}, []string{"zz"})
	if err != nil || again != root || len(nodes) != 0 {
		t.Fatal("no-op apply created nodes", len(nodes), err)
	}
	if empty := apply(t, s, root, nil, "a", "ab"); empty != EmptyRoot {
		t.Fatal("deleting everything must give the empty root")
	}
	if _, _, err := Apply(ctx, s, root, map[string][]byte{"x": nil}, []string{"x"}); err == nil {
		t.Fatal("write+delete accepted")
	}
	if _, _, err := Apply(ctx, s, root, nil, []string{"x", "x"}); err == nil {
		t.Fatal("duplicate delete accepted")
	}
	// Empty key is a valid state key.
	r2 := apply(t, s, EmptyRoot, map[string][]byte{"": []byte("root"), "k": []byte("v")})
	if v, ok, _ := Get(ctx, s, r2, nil); !ok || string(v) != "root" {
		t.Fatal("empty key lost")
	}
}

func TestPathCopyingWritesOnlyChangedPath(t *testing.T) {
	s := MapStore{}
	state := map[string][]byte{}
	for i := 0; i < 2000; i++ {
		state[fmt.Sprintf("acct/%06d", i)] = []byte("balance")
	}
	root := apply(t, s, EmptyRoot, state)
	_, nodes, err := Apply(ctx, s, root, map[string][]byte{"acct/001234": []byte("changed")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) > 16 {
		t.Fatalf("single update created %d nodes; path copying expected", len(nodes))
	}
}

func TestCorruptionDetected(t *testing.T) {
	s := MapStore{}
	root := apply(t, s, EmptyRoot, map[string][]byte{"alpha": []byte("1"), "beta": []byte("2"), "alps": []byte("3")})
	// Flip a byte in some non-root node: hash check must fail when reached.
	for id, enc := range s {
		if id == root {
			continue
		}
		bad := bytes.Clone(enc)
		bad[len(bad)-1] ^= 0xff
		s[id] = bad
		break
	}
	if _, _, err := Verify(ctx, s, root); !errors.Is(err, ErrCorrupt) {
		t.Fatal("corruption not detected:", err)
	}
	// A missing node is reported as missing, not as absence of the key.
	s2 := MapStore{}
	root2 := apply(t, s2, EmptyRoot, map[string][]byte{"alpha": []byte("1"), "beta": []byte("2")})
	for id := range s2 {
		if id != root2 {
			delete(s2, id)
		}
	}
	if _, _, err := Get(ctx, s2, root2, []byte("alpha")); !IsMissing(err) {
		t.Fatal("missing node not reported:", err)
	}
}

func TestReaderImplementsStateReader(t *testing.T) {
	s := MapStore{}
	root := apply(t, s, EmptyRoot, map[string][]byte{"p/1": []byte("x"), "p/2": nil, "q": []byte("z")})
	var r core.StateReader = NewReader(s, root, "commit")
	if _, err := r.Get(ctx, []byte("nope")); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	if v, err := r.Get(ctx, []byte("p/2")); err != nil || v == nil || len(v) != 0 {
		t.Fatal("present empty value", v, err)
	}
	got, err := core.ReadState(ctx, r)
	if err != nil || len(got) != 3 || r.Root() != "commit" {
		t.Fatal(got, err)
	}
	stop := errors.New("stop")
	if err := r.Scan(ctx, []byte("p/"), func([]byte, []byte) error { return stop }); err != stop {
		t.Fatal("callback error not returned unchanged:", err)
	}
}

func TestEncodingIsCanonical(t *testing.T) {
	s := MapStore{}
	apply(t, s, EmptyRoot, map[string][]byte{"a": []byte("1"), "ab": nil, "b": []byte("2"), "abc": []byte("3"), "\x01\x23": []byte("odd")})
	for id, enc := range s {
		n, err := decode(enc)
		if err != nil {
			t.Fatal(err)
		}
		if re := encode(n, func(r ref) NodeID { return r.id }); !bytes.Equal(re, enc) || hashNode(re) != id {
			t.Fatal("round trip changed encoding")
		}
	}
	for _, bad := range [][]byte{
		nil,
		{0x09},
		{tagLeaf, 0x01, 0x1f, 0x00},       // odd path with non-zero pad
		{tagLeaf, 0x80, 0x00, 0x00, 0x00}, // non-minimal varint
		{tagExt, 0x00},                    // empty extension path
		append([]byte{tagBranch, 0x00, 0x00}, 0x01, 0x00), // value only: must be a leaf
		{tagLeaf, 0x00, 0x00, 0x00},                       // trailing bytes
	} {
		if _, err := decode(bad); err == nil {
			t.Fatalf("accepted non-canonical %x", bad)
		}
	}
}

func FuzzDecode(f *testing.F) {
	s := MapStore{}
	apply(f, s, EmptyRoot, map[string][]byte{"a": []byte("1"), "ab": nil, "b": []byte("2")})
	for _, enc := range s {
		f.Add(enc)
	}
	f.Fuzz(func(t *testing.T, enc []byte) {
		n, err := decode(enc)
		if err != nil {
			return
		}
		// Whatever decodes must re-encode to the identical bytes.
		if re := encode(n, func(r ref) NodeID { return r.id }); !bytes.Equal(re, enc) {
			t.Fatalf("non-canonical accepted: %x -> %x", enc, re)
		}
	})
}

func BenchmarkApplySingleUpdate(b *testing.B) {
	for _, n := range []int{1_000, 100_000} {
		b.Run(fmt.Sprintf("state=%d", n), func(b *testing.B) {
			s := MapStore{}
			state := map[string][]byte{}
			for i := 0; i < n; i++ {
				state[fmt.Sprintf("k%012d", i)] = make([]byte, 64)
			}
			root := apply(b, s, EmptyRoot, state)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				w := map[string][]byte{fmt.Sprintf("k%012d", i%n): []byte{byte(i)}}
				if _, _, err := Apply(ctx, s, root, w, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
