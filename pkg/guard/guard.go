// Package guard keeps a panic on a goroutine from ending the process, for a
// part of the program that can be stopped and started again on its own: the
// local UI beside a connected server's agent. The part's context carries who to
// tell. Under any other context a panic ends the process, as without this
// package.
package guard

import (
	"context"
	"runtime/debug"
)

type handlerKey struct{}

// With answers a context whose guarded goroutines tell onPanic when they
// panic, and end. onPanic has to stop the whole part: what the goroutine was
// doing stays half done. It may be called several times, and at once.
func With(ctx context.Context, onPanic func(value any, stack []byte)) context.Context {
	return context.WithValue(ctx, handlerKey{}, onPanic)
}

// Go runs f on a guarded goroutine.
func Go(ctx context.Context, f func()) {
	go func() {
		defer Recover(ctx)
		f()
	}()
}

// Recover, when deferred, guards the goroutine it is deferred on.
func Recover(ctx context.Context) {
	onPanic, ok := ctx.Value(handlerKey{}).(func(any, []byte))
	if !ok {
		return // not recovered, so that the process ends with the real stack
	}
	if p := recover(); p != nil {
		onPanic(p, debug.Stack())
	}
}
