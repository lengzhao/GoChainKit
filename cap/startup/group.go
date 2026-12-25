// Package startup carries the admission barrier shared by recovering nodes.
package startup

import "context"

type Readiness interface{ Ready() bool }
type Barrier interface {
	Readiness
	Reserve(int)
	Fail(error)
	Arrive(context.Context) error
}
type key struct{}

func With(ctx context.Context, b Barrier) context.Context { return context.WithValue(ctx, key{}, b) }
func From(ctx context.Context) Barrier                    { b, _ := ctx.Value(key{}).(Barrier); return b }
