package composed

import (
	"bytes"
	"context"
	"math"
	"testing"
	"time"
)

type nextRule struct{ Rule }

func (nextRule) Position(_ context.Context, parent Envelope, h *Header) error {
	h.Timestamp = parent.Header.Timestamp + 10
	return nil
}
func (nextRule) Draft(_ context.Context, parent Envelope, h Header) ([]byte, error) {
	return bytes.Clone(parent.Proof), nil
}

type nextChoice struct{ Choice }

func (nextChoice) PlaceholderFinality(context.Context, Envelope) ([]byte, error) { return nil, nil }

func TestNextBlockContexts(t *testing.T) {
	ctx := context.Background()
	calls := 0
	p := &Protocol{binding: make([]byte, 32), rule: nextRule{}, choice: nextChoice{}, genesis: Envelope{Header: Header{Version: 1}}, cfg: Config{Producer: []byte("local"), Clock: func() time.Time { calls++; return time.Unix(1, 0) }}}
	old := Envelope{Header: Header{Version: 1, Binding: bytes.Clone(p.binding), Height: 4, Timestamp: 100}, Proof: []byte("aux")}
	parent, err := Wrap(old)
	if err != nil {
		t.Fatal(err)
	}
	history := nativeHistory{parent.ID(): parent}
	placeholder, err := p.Placeholder(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := Unwrap(placeholder)
	if !IsPlaceholder(v) || v.Header.Timestamp != 110 || v.Header.Height != 5 || len(v.Header.Consensus) != 0 || calls != 0 {
		t.Fatal("placeholder must use slot time and proof-free parent")
	}
	v.Header.Timestamp = 123
	v.Proof = []byte("seal")
	replay, err := p.executionContextFor(ctx, history, v)
	if err != nil {
		t.Fatal(err)
	}
	candidate, _ := Unwrap(replay.Candidate())
	if calls != 0 || replay.Timestamp() != 123 || len(candidate.Proof) != 0 || len(candidate.Header.Consensus) != 0 {
		t.Fatal("replay changed historical context")
	}
	admission, err := p.admissionContext(parent, history)
	if err != nil || admission.Timestamp() != 101 || admission.Height() != 5 || calls != 1 {
		t.Fatal("admission clock", err)
	}
	draft, err := p.Draft(ctx, parent, nil)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := Unwrap(draft)
	if d.Header.Timestamp != 110 || string(d.Header.Producer) != "local" || calls != 2 || len(d.Header.Consensus) != 0 {
		t.Fatal("draft context")
	}
	original, _ := Unwrap(parent)
	if !bytes.Equal(original.Proof, old.Proof) {
		t.Fatal("parent mutated")
	}
	for _, bad := range []Header{{Version: 1, Binding: old.Header.Binding, Height: math.MaxUint64}, {Version: 1, Binding: bytes.Repeat([]byte{1}, 32)}} {
		b, err := Wrap(Envelope{Header: bad})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Placeholder(ctx, b); err == nil {
			t.Error("placeholder accepted invalid parent")
		}
		if _, err := p.Draft(ctx, b, nil); err == nil {
			t.Error("draft accepted invalid parent")
		}
		if _, err := p.admissionContext(b, history); err == nil {
			t.Error("admission accepted invalid parent")
		}
	}
}
