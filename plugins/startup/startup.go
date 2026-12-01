// Package startup registers the CLI launcher; app.Main owns signals and exit.
package startup

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/lengzhao/GoChainKit/assembly"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/app"
	"github.com/lengzhao/pluginkit/app/launch"
	"github.com/lengzhao/pluginkit/build"
)

const usage = "Usage: gochainkit [--config presets/single.yaml] [--run-for duration]\n  --config string     node configuration (default presets/single.yaml)\n  --run-for duration  optional bounded development run (default 0)"

type launcher struct{}
type argumentError struct{ err error }

func (e *argumentError) Error() string { return e.err.Error() }
func (e *argumentError) Unwrap() error { return e.err }

func init() {
	pluginkit.Register("startup/gochainkit", func() (*launcher, error) { return &launcher{}, nil })
}

// Profile keeps the existing CLI while delegating process policy to app.Main.
func Profile() app.HostProfile {
	return app.HostProfile{
		Bootstrap:        map[string]any{"bootstrap": map[string]any{"use": "startup/gochainkit"}},
		FrameworkSignals: true,
		Finish:           finish,
	}
}

func (*launcher) Execute(ctx context.Context, call launch.Invocation) error {
	flags := flag.NewFlagSet("gochainkit", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "presets/single.yaml", "node configuration")
	duration := flags.Duration("run-for", 0, "optional bounded development run")
	if err := flags.Parse(call.Args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = fmt.Fprintln(call.Out, usage)
			return err
		}
		return &argumentError{err}
	}
	if *duration < 0 {
		return &argumentError{fmt.Errorf("run-for must not be negative")}
	}
	if flags.NArg() != 0 {
		return &argumentError{fmt.Errorf("unexpected positional arguments")}
	}
	var elapsed <-chan struct{}
	if *duration > 0 {
		bounded, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan struct{})
		timer := time.AfterFunc(*duration, func() { close(done); cancel() })
		defer timer.Stop()
		elapsed, ctx = done, bounded
	}
	file, err := os.Open(*path)
	if err != nil {
		return err
	}
	cfg, decodeErr := assembly.Decode(file)
	if err := errors.Join(decodeErr, file.Close()); err != nil {
		return err
	}
	err = launch.RunMain(ctx, cfg.Plugins, cfg.Root, call)
	if gracefulCancellation(err) {
		select {
		case <-elapsed:
			// Suppress only our bounded cancellation, never business/close errors.
			return nil
		default:
		}
	}
	return err
}

func finish(err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	var op *build.OperationError
	if gracefulCancellation(err) {
		return 0
	}
	errors.As(err, &op)
	fmt.Fprintln(stderr, err)
	var usageErr *argumentError
	if errors.As(err, &usageErr) && (op == nil || len(op.CleanupErrors()) == 0) {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	return 1
}

// Framework cancellation classification cannot know GoChainKit's typed business
// outcomes. Preserve them even when their underlying cause is context.Canceled,
// matching the consensus supervisors' error contract.
func gracefulCancellation(err error) bool {
	var committed *core.CommittedError
	var transaction *core.TransactionError
	var local *replicationcap.LocalServiceError
	if errors.As(err, &committed) || errors.As(err, &transaction) || errors.As(err, &local) {
		return false
	}
	var op *build.OperationError
	return errors.As(err, &op) && op.CancellationOnly()
}
