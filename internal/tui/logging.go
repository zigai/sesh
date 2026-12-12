package tui

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/rs/zerolog"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/session"
)

const (
	tuiOperationLoadCatalog             tuiLogOperation = "load_catalog"
	tuiOperationLoadRemoteCatalog       tuiLogOperation = "load_remote_catalog"
	tuiOperationLoadOriginSessions      tuiLogOperation = "load_origin_sessions"
	tuiOperationLoadAgentSummaries      tuiLogOperation = "load_agent_summaries"
	tuiOperationEnterLiveSession        tuiLogOperation = "enter_live_session"
	tuiOperationRestoreSavedSession     tuiLogOperation = "restore_saved_session"
	tuiOperationCreateSession           tuiLogOperation = "create_session"
	tuiOperationActivateAgentPane       tuiLogOperation = "activate_agent_pane"
	tuiOperationRenameSession           tuiLogOperation = "rename_session"
	tuiOperationKillSession             tuiLogOperation = "kill_session"
	tuiOperationDeleteSession           tuiLogOperation = "delete_session"
	tuiOperationResolveWorkingDirectory tuiLogOperation = "resolve_working_directory"
	tuiOperationSaveState               tuiLogOperation = "save_state"
	tuiOperationSnapshotSession         tuiLogOperation = "snapshot_session"
	tuiOperationRunAction               tuiLogOperation = "run_action"
	tuiOperationCustomFieldRun          tuiLogOperation = "custom_field_run"
	tuiOperationSaveInbox               tuiLogOperation = "save_inbox"
	tuiOperationOpen                    tuiLogOperation = "open"
	tuiOperationLoadEvidence            tuiLogOperation = "load_evidence"
	tuiOperationLoadTasks               tuiLogOperation = "load_tasks"
	tuiOperationLoadWork                tuiLogOperation = "load_work"
	tuiOperationLoadInbox               tuiLogOperation = "load_inbox"
	tuiOperationSyncTasks               tuiLogOperation = "sync_tasks"
	tuiOperationSyncWork                tuiLogOperation = "sync_work"
	tuiOperationLoadPaneLocations       tuiLogOperation = "load_pane_locations"
	tuiOperationSuggestPaths            tuiLogOperation = "suggest_paths"
)

const (
	tuiOperationFirstFrame = "first_frame"
	tuiOperationRowsShown  = "rows_shown"
)

const (
	tuiLogOutcomeSuccess tuiLogOutcome = iota
	tuiLogOutcomeFailure
	tuiLogOutcomeDegradation
	tuiLogOutcomeRecovery
)

const (
	tuiErrorOperationFailed      = "operation_failed"
	tuiErrorSessionAttached      = "session_attached"
	tuiErrorSessionAlreadyExists = "session_already_exists"
	tuiErrorSessionNotFound      = "session_not_found"
	tuiErrorInvalidSessionName   = "invalid_session_name"
	tuiErrorUncertainOutcome     = "uncertain_outcome"
	tuiErrorCanceled             = "canceled"
	tuiErrorTimedOut             = "timed_out"
	tuiErrorNotFound             = "not_found"
	tuiErrorNoServer             = "no_server"
	tuiErrorUnsupported          = "unsupported"
)

type tuiLogOperation string

type firstFrameTiming struct {
	load        time.Duration
	loaders     *sessionLoadTiming
	shimToInit  time.Duration
	hasShimInit bool
	apply       time.Duration
	renderWrite time.Duration
	hasRender   bool
	sinceLaunch time.Duration
	launched    bool
}

type pendingFirstFrame struct {
	readyAt   time.Time
	appliedAt time.Time
	loaders   *sessionLoadTiming
	rowsShown bool
}

type tuiLogOutcome uint8

type cacheWrite struct {
	attempted bool
	err       error
}

type tuiEpisodes struct {
	catalog         logging.Episode
	origin          logging.Episode
	remoteCatalog   logging.Episode
	agentSummaries  logging.Episode
	tasks           logging.Episode
	work            logging.Episode
	inbox           logging.Episode
	syncTasks       logging.Episode
	syncWork        logging.Episode
	paneLocations   logging.Episode
	pathSuggestions logging.Episode
	resourceCache   logging.Episode
	agentGitCache   logging.Episode
}

func knownTUIOperation(operation tuiLogOperation) bool {
	switch operation {
	case tuiOperationLoadCatalog,
		tuiOperationLoadRemoteCatalog,
		tuiOperationLoadOriginSessions,
		tuiOperationLoadAgentSummaries,
		tuiOperationEnterLiveSession,
		tuiOperationRestoreSavedSession,
		tuiOperationCreateSession,
		tuiOperationActivateAgentPane,
		tuiOperationRenameSession,
		tuiOperationKillSession,
		tuiOperationDeleteSession,
		tuiOperationResolveWorkingDirectory,
		tuiOperationSaveState,
		tuiOperationSnapshotSession,
		tuiOperationRunAction,
		tuiOperationCustomFieldRun,
		tuiOperationSaveInbox,
		tuiOperationOpen,
		tuiOperationLoadEvidence,
		tuiOperationLoadTasks,
		tuiOperationLoadWork,
		tuiOperationLoadInbox,
		tuiOperationSyncTasks,
		tuiOperationSyncWork,
		tuiOperationLoadPaneLocations,
		tuiOperationSuggestPaths:
		return true
	default:
		return false
	}
}

func classifyTUIErrorCode(err error) string {
	if err == nil {
		return tuiErrorOperationFailed
	}

	if code, ok := sentinelErrorCode(err); ok {
		return code
	}

	if outcome, ok := operationOutcome(
		err,
	); ok &&
		(outcome.Effect == gotmux.EffectUnspecified || outcome.Effect == gotmux.EffectUnknown) {
		return tuiErrorUncertainOutcome
	}

	return tuiErrorOperationFailed
}

func sentinelErrorCode(err error) (string, bool) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return tuiErrorTimedOut, true
	case errors.Is(err, context.Canceled):
		return tuiErrorCanceled, true
	}

	if code, ok := sessionErrorCode(err); ok {
		return code, true
	}

	if errors.Is(err, os.ErrNotExist) {
		return tuiErrorNotFound, true
	}

	return tmuxErrorCode(err)
}

func sessionErrorCode(err error) (string, bool) {
	switch {
	case errors.Is(err, session.ErrSessionAttached):
		return tuiErrorSessionAttached, true
	case errors.Is(err, session.ErrSessionAlreadyExists):
		return tuiErrorSessionAlreadyExists, true
	case errors.Is(err, session.ErrSessionNotFound):
		return tuiErrorSessionNotFound, true
	case errors.Is(err, session.ErrInvalidSessionName):
		return tuiErrorInvalidSessionName, true
	case errors.Is(err, session.ErrUncertain):
		return tuiErrorUncertainOutcome, true
	default:
		return "", false
	}
}

func tmuxErrorCode(err error) (string, bool) {
	switch {
	case errors.Is(err, gotmux.ErrNoServer):
		return tuiErrorNoServer, true
	case errors.Is(err, gotmux.ErrNotFound):
		return tuiErrorSessionNotFound, true
	case errors.Is(err, gotmux.ErrUnsupported), errors.Is(err, gotmux.ErrTransportUnsupported):
		return tuiErrorUnsupported, true
	default:
		return "", false
	}
}

func operationOutcome(err error) (gotmux.Outcome, bool) {
	operationErr, ok := errors.AsType[*gotmux.OperationError](err)
	if ok {
		return operationErr.Outcome, true
	}

	return gotmux.Outcome{Effect: gotmux.EffectNotSent, Steps: nil, Created: nil}, false
}

func logTUIFailure(
	ctx context.Context,
	operation tuiLogOperation,
	err error,
	details ...func(*zerolog.Event),
) {
	if !knownTUIOperation(operation) {
		return
	}

	event := zerolog.Ctx(ctx).Error().
		Str("component", "tui").
		Str("operation", string(operation)).
		Str("status", "failed").
		Str("reason", classifyTUIErrorCode(err)).
		Func(logging.Cause(err))

	withDetails(event, details).Msg("tui operation failed")
}

func logCacheWriteEpisode(
	ctx context.Context,
	cache string,
	err error,
	details ...func(*zerolog.Event),
) {
	logger := zerolog.Ctx(ctx)

	if err == nil {
		event := logger.Info().
			Str("component", "tui").
			Str("operation", "cache_write").
			Str("cache", cache).
			Str("status", "recovered")

		withDetails(event, details).Msg("tui cache write recovered")

		return
	}

	event := logger.Warn().
		Str("component", "tui").
		Str("operation", "cache_write").
		Str("cache", cache).
		Str("status", "failed").
		Func(logging.Cause(err))

	withDetails(event, details).Msg("tui cache write failed")
}

func logProviderEpisode(ctx context.Context, provider string, err error) {
	if err == nil {
		zerolog.Ctx(ctx).
			Info().
			Str("component", "tui").
			Str("operation", "read_provider").
			Str("provider", provider).
			Str("status", "recovered").
			Msg("tui provider recovered")

		return
	}

	zerolog.Ctx(ctx).
		Warn().
		Str("component", "tui").
		Str("operation", "read_provider").
		Str("provider", provider).
		Str("status", "degraded").
		Func(logging.Cause(err)).
		Msg("tui provider could not be read")
}

func logTUIDegradation(
	ctx context.Context,
	operation tuiLogOperation,
	err error,
	details ...func(*zerolog.Event),
) {
	if !knownTUIOperation(operation) {
		return
	}

	event := zerolog.Ctx(ctx).Warn().
		Str("component", "tui").
		Str("operation", string(operation)).
		Str("status", "degraded").
		Str("reason", classifyTUIErrorCode(err)).
		Func(logging.Cause(err))

	withDetails(event, details).Msg("tui operation degraded")
}

func logTUIEvent(
	ctx context.Context,
	operation tuiLogOperation,
	outcome tuiLogOutcome,
	details ...func(*zerolog.Event),
) {
	if !knownTUIOperation(operation) {
		return
	}

	logger := zerolog.Ctx(ctx)

	switch outcome {
	case tuiLogOutcomeSuccess:
		event := logger.Info().
			Str("component", "tui").
			Str("operation", string(operation)).
			Str("status", "ok")

		withDetails(event, details).Msg("tui operation completed")
	case tuiLogOutcomeFailure:
		logTUIFailure(ctx, operation, nil, details...)
	case tuiLogOutcomeDegradation:
		logTUIDegradation(ctx, operation, nil, details...)
	case tuiLogOutcomeRecovery:
		event := logger.Info().
			Str("component", "tui").
			Str("operation", string(operation)).
			Str("status", "recovered").
			Str("reason", "dependency_available")

		withDetails(event, details).Msg("tui dependency recovered")
	}
}

func observeTUIEpisode(
	ctx context.Context,
	episode *logging.Episode,
	operation tuiLogOperation,
	err error,
	failure tuiLogOutcome,
) {
	if !episode.Observe(err) {
		return
	}

	switch {
	case err == nil:
		logTUIEvent(ctx, operation, tuiLogOutcomeRecovery)
	case failure == tuiLogOutcomeFailure:
		logTUIFailure(ctx, operation, err)
	default:
		logTUIDegradation(ctx, operation, err)
	}
}

func observeCacheWrite(
	ctx context.Context,
	episode *logging.Episode,
	cache string,
	write cacheWrite,
	details ...func(*zerolog.Event),
) {
	if write.attempted && episode.Observe(write.err) {
		logCacheWriteEpisode(ctx, cache, write.err, details...)
	}
}

func withDetails(event *zerolog.Event, details []func(*zerolog.Event)) *zerolog.Event {
	for _, detail := range details {
		event.Func(detail)
	}

	return event
}

func logTUIFirstFrame(ctx context.Context, timing firstFrameTiming) {
	event := zerolog.Ctx(ctx).Info().
		Str("component", "tui").
		Str("operation", tuiOperationFirstFrame).
		Str("status", "ok").
		Int64("load_ms", timing.load.Milliseconds())

	if timing.loaders != nil {
		event.Int64("catalog_ms", timing.loaders.catalog.Milliseconds()).
			Int64("agents_ms", timing.loaders.agents.Milliseconds()).
			Func(agentPartTimings(timing.loaders.agentParts))
	}

	if timing.hasShimInit {
		event.Int64("shim_to_init_ms", timing.shimToInit.Milliseconds())
	}

	if timing.hasRender {
		event.Int64("apply_ms", timing.apply.Milliseconds()).
			Int64("render_write_ms", timing.renderWrite.Milliseconds())
	}

	if timing.launched {
		event.Int64("since_launch_ms", timing.sinceLaunch.Milliseconds())
	}

	event.Msg("tui first frame shown")
}

func logTUIRowsShown(
	ctx context.Context,
	sinceInit time.Duration,
	apply time.Duration,
	renderWrite time.Duration,
	hasRender bool,
	timing *sessionLoadTiming,
) {
	event := zerolog.Ctx(ctx).Info().
		Str("component", "tui").
		Str("operation", tuiOperationRowsShown).
		Str("status", "ok").
		Int64("since_init_ms", sinceInit.Milliseconds()).
		Int64("catalog_ms", timing.catalog.Milliseconds()).
		Int64("agents_ms", timing.agents.Milliseconds()).
		Func(agentPartTimings(timing.agentParts))

	if hasRender {
		event.Int64("apply_ms", apply.Milliseconds()).
			Int64("render_write_ms", renderWrite.Milliseconds())
	}

	event.Msg("tui rows shown after the first frame")
}

func agentPartTimings(parts AgentLoadTiming) func(*zerolog.Event) {
	return func(event *zerolog.Event) {
		event.Int64("agents_list_ms", parts.List.Milliseconds()).
			Int64("agents_names_ms", parts.Names.Milliseconds()).
			Int64("agents_titles_ms", parts.Titles.Milliseconds()).
			Int64("agents_panes_ms", parts.Panes.Milliseconds())
	}
}

func firstFrameTimingAt(
	initializedAt time.Time, launchedAt time.Time,
	load *sessionLoadTiming,
	now time.Time,
) firstFrameTiming {
	timing := firstFrameTiming{
		load:        0,
		loaders:     load,
		shimToInit:  0,
		hasShimInit: false,
		apply:       0,
		renderWrite: 0,
		hasRender:   false,
		sinceLaunch: 0,
		launched:    false,
	}
	if !initializedAt.IsZero() {
		timing.load = now.Sub(initializedAt)
	}

	if !launchedAt.IsZero() && !launchedAt.After(now) {
		timing.sinceLaunch = now.Sub(launchedAt)
		timing.launched = true

		if !initializedAt.IsZero() && !launchedAt.After(initializedAt) {
			timing.shimToInit = initializedAt.Sub(launchedAt)
			timing.hasShimInit = true
		}
	}

	return timing
}

func paintedRenderDurations(
	pending *pendingFirstFrame,
	paintedAt time.Time,
) (time.Duration, time.Duration, bool) {
	if pending.appliedAt.IsZero() {
		return 0, 0, false
	}

	var apply, renderWrite time.Duration
	if !pending.appliedAt.Before(pending.readyAt) {
		apply = pending.appliedAt.Sub(pending.readyAt)
	}

	if !paintedAt.Before(pending.appliedAt) {
		renderWrite = paintedAt.Sub(pending.appliedAt)
	}

	return apply, renderWrite, true
}

func paintedFirstFrameTiming(
	initializedAt time.Time,
	launchedAt time.Time,
	pending *pendingFirstFrame,
	paintedAt time.Time,
) firstFrameTiming {
	timing := firstFrameTimingAt(initializedAt, launchedAt, pending.loaders, pending.readyAt)
	if !launchedAt.IsZero() && !launchedAt.After(paintedAt) {
		timing.sinceLaunch = paintedAt.Sub(launchedAt)
		timing.launched = true
	}

	timing.apply, timing.renderWrite, timing.hasRender = paintedRenderDurations(pending, paintedAt)

	return timing
}
