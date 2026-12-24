package autosave

import (
	"context"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/spf13/cobra"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/automation"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/snapshot/engine"
	"github.com/zigai/sesh/internal/snapshot/store"
)

const (
	reasonRestorePending    = "restore_pending"
	reasonRestoreIncomplete = "restore_incomplete"
	reasonEpisodeMarker     = "episode_marker_failed"
	reasonRestoreTarget     = "restore_target_unavailable"
)

const (
	pendingRestoreHold pendingRestoreAction = iota
	pendingRestoreRun
	pendingRestoreSave
)

type pendingRestore struct {
	sessions      int
	serverStarted time.Time
}

type pendingRestoreAction int

func findPendingRestore(
	ctx context.Context,
	cmd *cobra.Command,
	server *gotmux.Server,
	repo *store.Repository,
) pendingRestore {
	// A save of explicitly selected sessions is deliberate and never held back.
	if explicit, _ := cmd.Flags().GetStringSlice("session"); len(explicit) > 0 {
		return pendingRestore{sessions: 0, serverStarted: time.Time{}}
	}

	// Saving every session now would replace the newest snapshot with the new server's scratch
	// state. An inspection failure is logged by the engine and lets the save go ahead.
	unrestored := engine.UnrestoredSessions(ctx, server, repo)

	return pendingRestore{
		sessions:      len(unrestored.Sessions),
		serverStarted: unrestored.ServerStarted,
	}
}

func decidePendingRestore(
	ctx context.Context,
	env commandState,
	server *gotmux.Server,
	repo *store.Repository,
	pending pendingRestore,
) pendingRestoreAction {
	targeted, err := engine.RestoreTargetedServer(ctx, repo, server)
	if err != nil {
		logPendingRestoreFailure(ctx, reasonRestoreTarget, err)

		return pendingRestoreHold
	}

	// A second restore would bring back sessions closed since, and holding back would stop every
	// later save.
	if targeted {
		return pendingRestoreSave
	}

	if !env.workspace.Config.Autosave.RestoreLastOnStart {
		return pendingRestoreHold
	}

	// A marker read failure holds the save; the hold path reports it when it claims the episode.
	if unhandled, err := env.pendingEpisodeUnhandled(pending); err == nil && unhandled {
		return pendingRestoreRun
	}

	return pendingRestoreHold
}

func (e commandState) pendingEpisodeUnhandled(pending pendingRestore) (bool, error) {
	if e.workspace.History == "" {
		return false, nil
	}

	unhandled, err := automation.EpisodeUnreported(
		automation.RestorePendingMarkerPath(e.workspace.History),
		pending.serverStarted.Unix(),
	)
	if err != nil {
		return false, oops.In("cli").With("operation", "read_restore_pending_marker").Wrap(err)
	}

	return unhandled, nil
}

func (e commandState) claimPendingEpisode(pending pendingRestore) (bool, error) {
	unhandled, err := e.pendingEpisodeUnhandled(pending)
	if err != nil || !unhandled {
		return false, err
	}

	if err := automation.RecordEpisodeReported(
		automation.RestorePendingMarkerPath(e.workspace.History),
		pending.serverStarted.Unix(),
	); err != nil {
		return false, oops.In("cli").With("operation", "record_restore_pending_marker").Wrap(err)
	}

	return true, nil
}

func (e commandState) claimPendingReport(ctx context.Context, pending pendingRestore) bool {
	claimed, err := e.claimPendingEpisode(pending)
	if err != nil {
		logPendingRestoreFailure(ctx, reasonEpisodeMarker, err)
	}

	return claimed
}

func (e commandState) reportRestoreIncomplete(ctx context.Context, pending pendingRestore) {
	if !e.claimPendingReport(ctx, pending) {
		return
	}

	zerolog.Ctx(ctx).Warn().
		Str("component", "snapshot").
		Str("operation", "autosave").
		Str("status", statusDegraded).
		Str("reason", reasonRestoreIncomplete).
		Int("sessions", pending.sessions).
		Msg("autosave resumed after a restore with saved sessions missing")
}

func (e commandState) reportPendingRestore(ctx context.Context, pending pendingRestore) {
	if !e.claimPendingReport(ctx, pending) {
		return
	}

	zerolog.Ctx(ctx).Warn().
		Str("component", "snapshot").
		Str("operation", "autosave").
		Str("status", statusSkipped).
		Str("reason", reasonRestorePending).
		Int("sessions", pending.sessions).
		Msg("tmux started after the newest snapshot and its saved sessions are not restored")
}

func logPendingRestoreFailure(ctx context.Context, reason string, err error) {
	zerolog.Ctx(ctx).Warn().
		Str("component", "snapshot").
		Str("operation", "autosave").
		Str("status", statusDegraded).
		Str("reason", reason).
		Func(logging.Cause(err)).Msg("pending restore state could not be checked")
}
