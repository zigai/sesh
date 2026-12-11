//go:build linux || darwin

package picker

import (
	"errors"
	"runtime/debug"

	"github.com/rs/zerolog"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/logging"
)

// panicError carries a recovered panic without exposing its value through Error or Unwrap, so an
// arbitrary payload neither reaches the logs nor passes for an error the picker returned.
type panicError struct {
	value any
	stack string
}

func (e *panicError) Error() string {
	return "picker panicked"
}

func recoveredPanic(operation string, value any) error {
	// Called from the recovering deferred function, so debug.Stack still holds the panicking frames.
	return oops.In("cli").
		Code("panic").
		With("operation", operation).
		Wrap(&panicError{value: value, stack: string(debug.Stack())})
}

func panicked(err error) bool {
	_, ok := errors.AsType[*panicError](err)

	return ok
}

func panicFields(err error) func(*zerolog.Event) {
	return func(event *zerolog.Event) {
		if recovered, ok := errors.AsType[*panicError](err); ok {
			event.Func(logging.PanicFields(recovered.value, []byte(recovered.stack)))
		}
	}
}
