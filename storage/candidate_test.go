package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/replication"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/statetree"
)

type candidateReadFault struct {
	capstorage.Database
	err error
}

func (d candidateReadFault) View(context.Context, func(capstorage.Reader) error) error {
	return d.err
}

func TestCandidateNodeReadFailure(t *testing.T) {
	disk := errors.New("failed tree read")
	for _, fault := range []error{capstorage.ErrNotFound, errors.Join(capstorage.ErrNotFound, disk)} {
		store := newNodeStore(0, func() (capstorage.Database, error) {
			return candidateReadFault{err: fault}, nil
		})
		view := &candidateView{base: store}
		_, err := view.Node(t.Context(), statetree.NodeID{1})
		var local *replication.LocalServiceError
		if !errors.As(err, &local) || !errors.Is(err, statetree.ErrMissing) || errors.Is(err, disk) != errors.Is(fault, disk) {
			t.Fatalf("backend %v, candidate %v", fault, err)
		}
	}
}
