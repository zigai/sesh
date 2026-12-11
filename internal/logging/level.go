//go:build linux || darwin

package logging

import (
	"strings"

	"github.com/rs/zerolog"
)

// ParseLevel reads a configured log level: trace, debug, info, warn, error or disabled. Case and
// surrounding space are ignored, and an empty value means info.
func ParseLevel(raw string) (zerolog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return zerolog.InfoLevel, nil
	case "trace":
		return zerolog.TraceLevel, nil
	case "debug":
		return zerolog.DebugLevel, nil
	case "warn":
		return zerolog.WarnLevel, nil
	case "error":
		return zerolog.ErrorLevel, nil
	case "disabled":
		return zerolog.Disabled, nil
	default:
		return zerolog.NoLevel, wrapErr(ErrLogLevelInvalid, "log_level_invalid", "parse log level")
	}
}
