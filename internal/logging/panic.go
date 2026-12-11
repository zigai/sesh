//go:build linux || darwin

package logging

import (
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/rs/zerolog"
)

// PanicFields returns a field function for [zerolog.Event.Func] that records the recovered value's
// Go type and stack trace without formatting arbitrary panic payloads that could carry sensitive
// data. Go runtime fault messages ([runtime.Error]) are safe and recorded under "panic".
func PanicFields(recovered any, stack []byte) func(*zerolog.Event) {
	if len(stack) == 0 {
		stack = debug.Stack()
	}

	return func(event *zerolog.Event) {
		event.Str("panic_type", fmt.Sprintf("%T", recovered))

		if runtimeErr, ok := recovered.(runtime.Error); ok {
			event.Str("panic", runtimeErr.Error())
		}

		event.Str("stack", string(stack))
	}
}
