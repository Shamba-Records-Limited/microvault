// Package background guards goroutines that outlive the request or call that
// started them.
package background

import (
	"context"
	"log/slog"
	"runtime/debug"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// Recover logs a panic instead of letting it end the process. Defer it
// directly, first, in the goroutine it guards.
func Recover(ctx context.Context, name string) {
	if r := recover(); r != nil {
		err := oops.In("background").Code(pkgErrors.CodePanicRecovered).With("task", name).Errorf("%v", r)
		slog.ErrorContext(ctx, "background task panicked",
			slog.String("task", name), slog.Any("error", err), slog.String("stack", string(debug.Stack())))
	}
}

// Go runs fn in a guarded goroutine.
func Go(ctx context.Context, name string, fn func(context.Context)) {
	go func() {
		defer Recover(ctx, name)
		fn(ctx)
	}()
}
