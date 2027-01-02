package contract

import (
	"context"

	"github.com/lengzhao/GoChainKit/core"
)

// ObjectHost operates on the current execution journal. Contract and Sender
// are authenticated frame identities, never supplied by guest arguments.
type ObjectHost interface {
	ApplyObject(context.Context, ObjectRequest) (ObjectResult, error)
}
type ObjectRequest struct {
	Contract, Sender   core.ID
	ID, Op, Key, Owner string
	Amount, To         string
	Blocks             uint64
	Value              []byte
}
type ObjectResult struct {
	Balance              string
	Expiry               uint64
	Exists               bool
	Owner                string
	Value                []byte
	Rent                 uint64
	Fields, Names, Bytes int
	Found                bool
}
