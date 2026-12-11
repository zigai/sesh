package clibase

import (
	"context"

	"github.com/rs/zerolog"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/logging"
)

type logLevelSetterKey struct{}

// WithLogLevelSetter returns a context through which SetLogLevel changes the level of the running
// command's log sink.
func WithLogLevelSetter(ctx context.Context, set func(zerolog.Level)) context.Context {
	return context.WithValue(ctx, logLevelSetterKey{}, set)
}

// SetLogLevel applies a reloaded settings.log_level to the running command's log sink. It does
// nothing when the command has no log sink or its level was set with --log-level.
func SetLogLevel(ctx context.Context, rawLevel string) error {
	level, err := logging.ParseLevel(rawLevel)
	if err != nil {
		return oops.In("cli").
			Code("config_failed").
			With("operation", "set_log_level").
			Wrap(err)
	}

	if set, ok := ctx.Value(logLevelSetterKey{}).(func(zerolog.Level)); ok {
		set(level)
	}

	return nil
}
