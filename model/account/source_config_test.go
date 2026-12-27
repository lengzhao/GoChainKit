package account

import "testing"

func TestSourceBounds(t *testing.T) {
	s := SourceConfig{Compiler: [32]byte{1}, Runtime: [32]byte{2}, BaseGas: 1, MaxSourceBytes: 2, BlockCount: 1, BlockBytes: 2, PendingCount: 1, PendingBytes: 2, Work: 1, ABIBytes: 1, DueWork: 1, DueABIBytes: 1}
	c, err := s.normalized()
	if err != nil || c.validHeight(^uint64(0)-29) || !c.validHeight(^uint64(0)-30) {
		t.Fatal(err)
	}
	s.Window = new(uint64)
	if _, err = s.normalized(); err == nil {
		t.Fatal("zero window")
	}
	s.Window = nil
	s.ByteGas = ^uint64(0)
	if _, err = s.normalized(); err == nil {
		t.Fatal("gas overflow")
	}
}
