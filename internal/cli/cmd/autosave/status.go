package autosave

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/zigai/sesh/internal/automation"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/daemon"
	"github.com/zigai/sesh/internal/logging"
)

type resultJSON struct {
	Status           string `json:"status"`
	Reason           string `json:"reason"`
	Attempt          string `json:"attempt,omitempty"`
	Generation       string `json:"generation,omitempty"`
	Snapshot         string `json:"snapshotStatus,omitempty"`
	HistoryState     string `json:"historyState,omitempty"`
	RepositoryState  string `json:"repositoryState,omitempty"`
	FinalSaveState   string `json:"finalSaveState,omitempty"`
	FinalSaveAt      int64  `json:"finalSaveCompletedAt,omitempty"`
	Recorded         bool   `json:"recorded"`
	Restorable       int    `json:"restorableSessions,omitempty"`
	Abandoned        int    `json:"abandonedRestores,omitempty"`
	ElapsedSec       int64  `json:"elapsedSeconds"`
	IntervalM        int    `json:"intervalMinutes"`
	DaemonState      string `json:"daemonState"`
	DaemonPhase      string `json:"daemonPhase,omitempty"`
	InhibitorsHeld   bool   `json:"inhibitorsHeld"`
	LogindDelayMS    int64  `json:"logindDelayMillis,omitempty"`
	ServerManagement string `json:"serverManagement,omitempty"`
	MaintenanceState string `json:"maintenanceState,omitempty"`
}

func DaemonRuntimeState(ctx context.Context, socket string) (string, daemon.RuntimeStatus) {
	state, status, _, _ := InspectDaemonRuntimeState(ctx, socket)

	return state, status
}

func InspectDaemonRuntimeState(
	ctx context.Context,
	socket string,
) (string, daemon.RuntimeStatus, string, error) {
	path, err := daemon.RuntimeStatusPath(os.Getenv("XDG_RUNTIME_DIR"), socket)
	if err != nil {
		logStateUnavailable(ctx, "daemon_runtime_state", err)

		return daemonUnverifiable, emptyDaemonRuntimeStatus(), "", err
	}

	status, err := daemon.QueryRuntimeStatus(ctx, path)
	if err == nil {
		if status.Phase != daemon.RuntimePhaseRunning || !status.InhibitorsHeld {
			return daemonNotReady, status, path, nil
		}

		return daemonReady, status, path, nil
	}

	if errors.Is(err, os.ErrNotExist) {
		return daemonAbsent, emptyDaemonRuntimeStatus(), path, nil
	}

	if errors.Is(err, unix.ECONNREFUSED) {
		return daemonStale, emptyDaemonRuntimeStatus(), path, nil
	}

	logStateUnavailable(ctx, "daemon_runtime_state", err)

	return daemonUnverifiable, emptyDaemonRuntimeStatus(), path, err
}

func emptyDaemonRuntimeStatus() daemon.RuntimeStatus {
	return daemon.RuntimeStatus{
		Protocol:          0,
		Phase:             "",
		InhibitorsHeld:    false,
		LogindDelayMillis: 0,
		ServerManagement:  "",
		EndpointID:        "",
		PID:               0,
		BootID:            "",
		ProcessStartTicks: 0,
	}
}

func newStatusCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "status",
		Short:       "Report autosave configuration, durable state and due state",
		Args:        clibase.UsageArgs(cobra.NoArgs),
		RunE:        runAutosaveStatus,
		Annotations: map[string]string{clibase.AnnotationOperation: "status"},
	}

	clibase.AddJSONFlag(cmd)

	return cmd
}

func runAutosaveStatus(cmd *cobra.Command, _ []string) error {
	env, err := ResolveEnv(cmd)
	if err != nil {
		return err
	}

	ctx := clibase.CommandContext(cmd)

	outcome := newOutcome(decisionStatus(env.decision), env.decision.Reason)
	outcome.history = env.historyState()
	outcome.repository = env.repositoryState(ctx)
	outcome.daemonState, outcome.daemonStatus = DaemonRuntimeState(ctx, env.workspace.Socket)

	outcome.finalSave, outcome.finalSaveAt = env.finalSaveState(ctx)
	if outcome.finalSaveAt > 0 {
		outcome.finalSaveAge = time.Since(time.Unix(outcome.finalSaveAt, 0))
	}

	if env.historyErr != nil {
		outcome.status = statusDegraded
		outcome.reason = automation.ReasonHistoryUnavailable

		err := clibase.NewExitError(
			clibase.ExitCodeGeneral,
			errors.Join(errAutosaveHistoryUnavailable, env.historyErr),
		)
		if clibase.JSONOutputEnabled(ctx, cmd) {
			return clibase.WriteJSONResultError(cmd, payload(env, outcome), err)
		}

		return errors.Join(clibase.WriteOutput(cmd, "%s", statusSummary(env, outcome)), err)
	}

	if clibase.JSONOutputEnabled(ctx, cmd) {
		return clibase.WriteJSONResult(cmd, payload(env, outcome))
	}

	return clibase.WriteOutput(cmd, "%s", statusSummary(env, outcome))
}

func logStateUnavailable(ctx context.Context, state string, err error) {
	zerolog.Ctx(ctx).Warn().Str("component", "snapshot").Str("operation", "inspect_"+state).
		Str("status", statusDegraded).Str("reason", "state_unavailable").Func(logging.Cause(err)).
		Msg("automatic snapshot state could not be read")
}

func (e commandState) historyState() string {
	if !e.historyKnown {
		return historyUnavailable
	}

	if e.decision.Reason == automation.ReasonNeverRun {
		return historyNeverRun
	}

	return historyRecorded
}

func (e commandState) repositoryState(ctx context.Context) string {
	repository, err := e.workspace.OpenExistingRepository(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return repositoryMissing
		}

		logStateUnavailable(ctx, "repository_state", err)

		return ""
	}

	state, stateErr := automation.InspectStartupState(ctx, repository)

	closeErr := repository.Close()

	if err := errors.Join(stateErr, closeErr); err != nil {
		logStateUnavailable(ctx, "repository_state", err)

		return ""
	}

	switch {
	case state.RecoveryRequired:
		return repositoryRecovery
	case state.Generation == "":
		return repositoryEmpty
	default:
		return repositoryReady
	}
}

func (e commandState) finalSaveState(ctx context.Context) (string, int64) {
	status, err := automation.ReadFinalSaveStatus(e.workspace.FinalSaveStatus)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logStateUnavailable(ctx, "final_save_state", err)
		}

		return "", 0
	}

	if status.Incomplete {
		return automation.FinalSaveIncomplete, status.CompletedAtUnix
	}

	return status.Result, status.CompletedAtUnix
}

func decisionStatus(decision automation.DueDecision) string {
	if decision.Due {
		return "due"
	}

	if decision.Reason == automation.ReasonDisabled {
		return "disabled"
	}

	if decision.Reason == automation.ReasonHistoryUnavailable {
		return statusDegraded
	}

	return "not_due"
}

func renderAutosaveResult(
	ctx context.Context,
	cmd *cobra.Command,
	env commandState,
	outcome outcome,
) error {
	logAutosaveSkip(ctx, cmd, outcome)

	if clibase.JSONOutputEnabled(ctx, cmd) {
		return clibase.WriteJSONResult(cmd, payload(env, outcome))
	}

	return clibase.WriteOutput(cmd, "%s", summary(env, outcome))
}

func logAutosaveSkip(ctx context.Context, cmd *cobra.Command, outcome outcome) {
	if outcome.status != statusSkipped && outcome.reason != automation.ReasonDisabled &&
		outcome.reason != automation.ReasonNotDue {
		return
	}

	switch outcome.reason {
	case automation.ReasonDisabled, automation.ReasonNotDue, automation.ReasonRepositoryMissing,
		reasonLockBusy, reasonTmuxNotRunning, reasonNoSessions, reasonRestorePending, reasonAnnouncedStopSaved:
	default:
		return
	}

	// A pending restore holds every timer run until it is resolved; the episode's first run
	// already reported it as a warning.
	level := zerolog.InfoLevel

	if outcome.reason == reasonRestorePending {
		level = zerolog.DebugLevel
	}

	zerolog.Ctx(ctx).WithLevel(level).Str("component", "snapshot").
		Str("operation", cmd.Annotations[clibase.AnnotationOperation]).Str("status", statusSkipped).
		Str("reason", outcome.reason).Msg("automatic snapshot operation skipped")

	if cmd.Annotations == nil {
		cmd.Annotations = make(map[string]string)
	}

	cmd.Annotations[clibase.AnnotationSuccessOwned] = "true"
}

func payload(env commandState, outcome outcome) resultJSON {
	return resultJSON{
		Status:           outcome.status,
		Reason:           outcome.reason,
		Attempt:          outcome.attempt,
		Generation:       outcome.generation,
		Snapshot:         outcome.snapshot,
		HistoryState:     outcome.history,
		RepositoryState:  outcome.repository,
		FinalSaveState:   outcome.finalSave,
		FinalSaveAt:      outcome.finalSaveAt,
		Recorded:         outcome.recorded,
		Restorable:       outcome.restorable,
		Abandoned:        outcome.abandoned,
		ElapsedSec:       int64(env.decision.Elapsed.Seconds()),
		IntervalM:        int(env.interval.Minutes()),
		DaemonState:      outcome.daemonState,
		DaemonPhase:      string(outcome.daemonStatus.Phase),
		InhibitorsHeld:   outcome.daemonStatus.InhibitorsHeld,
		LogindDelayMS:    outcome.daemonStatus.LogindDelayMillis,
		ServerManagement: outcome.daemonStatus.ServerManagement,
		MaintenanceState: outcome.maintenance,
	}
}

func renderAutosaveDegraded(
	ctx context.Context,
	cmd *cobra.Command,
	env commandState,
	outcome outcome,
	err error,
) error {
	if err == nil {
		return renderAutosaveResult(ctx, cmd, env, outcome)
	}

	// The runtime logs the failure, so no skip record is written here.
	if clibase.JSONOutputEnabled(ctx, cmd) {
		return clibase.WriteJSONResultError(cmd, payload(env, outcome), err)
	}

	if writeErr := clibase.WriteOutput(cmd, "%s", summary(env, outcome)); writeErr != nil {
		return errors.Join(writeErr, err)
	}

	return err
}
