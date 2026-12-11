package autosave

import (
	"context"
	"errors"
	"os"

	"github.com/rs/zerolog"

	"github.com/zigai/sesh/internal/automation"
	"github.com/zigai/sesh/internal/logging"
)

const (
	reasonFinalSaveMissing      = "final_save_missing"
	reasonFinalSaveUnverifiable = "final_save_unverifiable"
)

func previousShutdownUnsaved(lastSavedUnix int64, finalSaveUnix int64, bootUnix int64) bool {
	return lastSavedUnix > 0 && lastSavedUnix < bootUnix && finalSaveUnix < lastSavedUnix
}

func reportUnsavedShutdownSinceBoot(ctx context.Context, env Env) {
	if env.workspace.History == "" || env.lastSavedUnix <= 0 {
		return
	}

	bootUnix, err := bootTimeUnix()
	if err != nil {
		logFinalSaveCheckFailure(ctx, err)

		return
	}

	reportUnsavedShutdown(
		ctx,
		env.workspace.FinalSaveStatus,
		automation.UnsavedShutdownMarkerPath(env.workspace.History),
		env.lastSavedUnix,
		bootUnix,
	)
}

func reportUnsavedShutdown(
	ctx context.Context,
	statusPath string,
	markerPath string,
	lastSavedUnix int64,
	bootUnix int64,
) {
	finalSaveUnix := int64(0)

	status, err := automation.ReadFinalSaveStatus(statusPath)
	switch {
	case err == nil:
		finalSaveUnix = status.CompletedAtUnix
	case !errors.Is(err, os.ErrNotExist):
		logFinalSaveCheckFailure(ctx, err)

		return
	}

	if !previousShutdownUnsaved(lastSavedUnix, finalSaveUnix, bootUnix) {
		return
	}

	// The boot counts as reported only once the warning is written, so a run whose log level
	// filters it out leaves the boot for a later run to report.
	event := zerolog.Ctx(ctx).Warn()
	if !event.Enabled() {
		return
	}

	// Startup restores retry until a save succeeds after boot; the boot is reported once. An
	// unreadable marker reports again, and recording the episode replaces it.
	unreported, err := automation.EpisodeUnreported(markerPath, bootUnix)
	if err != nil {
		logUnsavedShutdownMarkerFailure(ctx, err)
	} else if !unreported {
		event.Discard()

		return
	}

	if err := automation.RecordEpisodeReported(markerPath, bootUnix); err != nil {
		logUnsavedShutdownMarkerFailure(ctx, err)
	}

	event.
		Str("component", "snapshot").
		Str("operation", "final-save").
		Str("status", "degraded").
		Str("reason", reasonFinalSaveMissing).
		Int64("last_save_before_boot_s", bootUnix-lastSavedUnix).
		Msg("previous shutdown left no final save")
}

func logFinalSaveCheckFailure(ctx context.Context, err error) {
	zerolog.Ctx(ctx).Warn().
		Str("component", "snapshot").
		Str("operation", "final-save").
		Str("status", "degraded").
		Str("reason", reasonFinalSaveUnverifiable).
		Func(logging.Cause(err)).
		Msg("previous shutdown could not be checked for a final save")
}

func logUnsavedShutdownMarkerFailure(ctx context.Context, err error) {
	zerolog.Ctx(ctx).Warn().
		Str("component", "snapshot").
		Str("operation", "final-save").
		Str("status", "degraded").
		Str("reason", reasonEpisodeMarker).
		Func(logging.Cause(err)).
		Msg("previous shutdown report state could not be checked")
}
