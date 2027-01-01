package account

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/core"
)

type indexHistory struct {
	head    core.ID
	reads   int
	parents map[core.ID]core.ID
}

func (h *indexHistory) HeadID(context.Context) (core.ID, error) { return h.head, nil }
func (h *indexHistory) ReceiptBlock(_ context.Context, id core.ID) (core.ID, []core.Receipt, error) {
	h.reads++
	p, ok := h.parents[id]
	if !ok {
		return "", nil, core.ErrNotFound
	}
	return p, nil, nil
}
func (h *indexHistory) IndexMessages(id core.ID, _ []core.Receipt) (map[[32]byte]query.MessageLocation, error) {
	return map[[32]byte]query.MessageLocation{{id[0]}: {Block: id}}, nil
}
func TestMessageIndexCanonicalHistory(t *testing.T) {
	h := &indexHistory{head: "b", parents: map[core.ID]core.ID{"a": "", "b": "a", "c": "b", "b2": "a", "d": "b2"}}
	var idx messageIndex
	check := func(key byte, want core.ID, reads int) {
		t.Helper()
		got, ok, err := idx.lookup(context.Background(), h, h, [32]byte{key})
		if err != nil || ok != (want != "") || got.Block != want || h.reads != reads {
			t.Fatalf("lookup %c: %+v %v %v reads=%d", key, got, ok, err, h.reads)
		}
	}
	check('b', "b", 2)
	check('a', "a", 2)
	h.head = "c"
	check('c', "c", 3)
	h.head = "missing"
	if _, _, err := idx.lookup(context.Background(), h, h, [32]byte{}); err == nil {
		t.Fatal("missing history accepted")
	}
	h.head = "c"
	check('c', "c", 4)
	h.head = "d"
	check('b', "b2", 6)
	check('c', "", 6)
	var fresh messageIndex
	got, ok, err := fresh.lookup(context.Background(), h, h, [32]byte{'b'})
	if err != nil || !ok || got.Block != "b2" || h.reads != 9 {
		t.Fatal(got, ok, err, h.reads)
	}
}

type derivedHistory struct{ query.AccountReader }

func (derivedHistory) HeadID(context.Context) (core.ID, error) { return "b", nil }
func (derivedHistory) ReceiptBlock(context.Context, core.ID) (core.ID, []core.Receipt, error) {
	return "", []core.Receipt{{Data: []byte("local")}, {Data: []byte("derived")}}, nil
}
func (derivedHistory) IndexMessages(block core.ID, _ []core.Receipt) (map[[32]byte]query.MessageLocation, error) {
	return map[[32]byte]query.MessageLocation{{1}: {Derived: true, Block: block, Index: 1, Tx: "parent", Origin: 2}}, nil
}
func TestDerivedMessageSource(t *testing.T) {
	h := derivedHistory{}
	routes := Routes{engine: h, history: h}
	req := httptest.NewRequest("GET", "/", nil)
	req.SetPathValue("id", "01"+strings.Repeat("00", 31))
	w := httptest.NewRecorder()
	routes.source(w, req)
	var result struct {
		Found             bool
		ParentMessage, Tx string
		Data              []byte
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 || !result.Found || result.ParentMessage != "706172656e74" || result.ParentMessage != result.Tx || string(result.Data) != "derived" {
		t.Fatalf("response %d %s", w.Code, w.Body.String())
	}
}
