package autosave

import (
	"context"

	"github.com/rs/zerolog"

	"github.com/zigai/sesh/internal/automation"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/snapshot/engine"
	"github.com/zigai/sesh/internal/snapshot/store"
)

func (e commandState) reportRestorableSessions(ctx context.Context, repo *store.Repository) int {
	if e.workspace.History == "" || e.lastSavedUnix <= 0 {
		return 0
	}

	markerPath := automation.ServerLossMarkerPath(e.workspace.History)

	unreported, err := automation.EpisodeUnreported(markerPath, e.lastSavedUnix)
	if err != nil {
		logLossMarkerFailure(ctx, err)

		return 0
	}

	if !unreported {
		return 0
	}

	count := engine.RestorableSessionCount(ctx, repo)
	if count == 0 {
		return 0
	}

	// An unrecorded episode is reported again by the next run instead of being hidden now.
	if err := automation.RecordEpisodeReported(markerPath, e.lastSavedUnix); err != nil {
		logLossMarkerFailure(ctx, err)
	}

	zerolog.Ctx(ctx).Warn().
		Str("component", "snapshot").
		Str("operation", "autosave").
		Str("status", statusSkipped).
		Str("reason", reasonRestorableSessions).
		Int("sessions", count).
		Msg("tmux is not running and a snapshot has restorable sessions")

	return count
}

func logLossMarkerFailure(ctx context.Context, err error) {
	zerolog.Ctx(ctx).Warn().
		Str("component", "snapshot").
		Str("operation", "autosave").
		Str("status", statusDegraded).
		Str("reason", reasonEpisodeMarker).
		Func(logging.Cause(err)).
		Msg("restorable session report state could not be checked")
}
