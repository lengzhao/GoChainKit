package terminal

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"

	walletkit "github.com/lengzhao/WalletKit"
)

// TerminalPrompt uses a fresh challenge so a buffered answer cannot approve another request.
func TerminalPrompt(in io.Reader, out io.Writer) func(context.Context, string) error {
	return func(ctx context.Context, review string) error {
		var token [6]byte
		rand.Read(token[:])
		code := fmt.Sprintf("%x", token)
		if _, err := fmt.Fprintf(out, "%s\nType %s to sign or cancel to decline: ", review, code); err != nil {
			return err
		}
		var answer string
		if _, err := fmt.Fscan(in, &answer); err != nil || answer != code {
			return walletkit.ErrRejected
		}
		return ctx.Err()
	}
}
