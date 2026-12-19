package execution

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/core"
)

func MessageKey(id [32]byte) string { return "shard/message/" + string(id[:]) }

// ReadMessageResult reads the result of message id on the shard whose state s is.
func ReadMessageResult(ctx context.Context, s core.StateReader, id [32]byte) (query.MessageResult, bool, error) {
	data, err := s.Get(ctx, []byte(MessageKey(id)))
	if errors.Is(err, core.ErrNotFound) {
		return query.MessageResult{}, false, nil
	}
	if err != nil {
		return query.MessageResult{}, false, err
	}
	if len(data) < 9 || int(data[0]) >= len(outcomes) {
		return query.MessageResult{}, false, fmt.Errorf("invalid message result")
	}
	return query.MessageResult{Status: outcomes[data[0]], GasUsed: binary.BigEndian.Uint64(data[1:]), Output: data[9:]}, true, nil
}

var outcomes = [...]string{"success", "failed", "outOfGas"}

func EncodeMessageResult(r query.MessageResult) ([]byte, error) {
	for code, name := range outcomes {
		if name == r.Status {
			return append(binary.BigEndian.AppendUint64([]byte{byte(code)}, r.GasUsed), r.Output...), nil
		}
	}
	return nil, fmt.Errorf("unknown message status %q", r.Status)
}
