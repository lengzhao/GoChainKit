// Package command defines the explicit shard CLI plugin boundary.
package command

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

type Handler func(context.Context, []string) error
type Registry map[string]Handler

func (r Registry) Add(name string, h Handler) {
	if name == "" || h == nil || r[name] != nil {
		panic("invalid or duplicate shard command: " + name)
	}
	r[name] = h
}
func (r Registry) Usage() string {
	return "usage: " + filepath.Base(os.Args[0]) + " " + strings.Join(slices.Sorted(maps.Keys(r)), "|") + " [flags]"
}
func (r Registry) Run(ctx context.Context, args []string) error {
	if len(args) == 0 || r[args[0]] == nil {
		return errors.New(r.Usage())
	}
	return r[args[0]](ctx, args[1:])
}

func (r Registry) Main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, r.Usage())
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := r.Run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
