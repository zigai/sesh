package autosave

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/samber/oops"
	"github.com/spf13/cobra"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/automation"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/snapshot/capture"
	"github.com/zigai/sesh/internal/snapshot/engine"
	"github.com/zigai/sesh/internal/snapshot/model"
	"github.com/zigai/sesh/internal/snapshot/restore"
	"github.com/zigai/sesh/internal/snapshot/store"
)

type heldStartupRestore struct {
	repo *store.Repository
	lock *automation.SaveLock
}

func newRestoreOnStartCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "restore-on-start",
		Short: "Restore the newest saved snapshot when explicitly configured",
		Long: "Restore the newest saved snapshot when explicitly configured.\n\n" +
			"When the latest save failed or never finished, the newest saved generation is restored and reported. " +
			"A pending saved-session deletion or an active restore operation refuses automatic restoration.",
		Args:        clibase.UsageArgs(cobra.NoArgs),
		RunE:        runAutosaveRestoreOnStart,
		Annotations: map[string]string{clibase.AnnotationOperation: "restore-on-start"},
	}

	clibase.AddJSONFlag(cmd)

	return cmd
}

func runAutosaveRestoreOnStart(cmd *cobra.Command, _ []string) error {
	ctx := clibase.CommandContext(cmd)

	env, err := ResolveEnv(cmd)
	if err != nil {
		return err
	}

	held, err := acquireStartupRestore(ctx, cmd, env)
	if held == nil {
		return err
	}

	return restoreUnderLock(ctx, cmd, env, held)
}

func acquireStartupRestore(
	ctx context.Context,
	cmd *cobra.Command,
	env commandState,
) (*heldStartupRestore, error) {
	env.reportUnsavedShutdownSinceBoot(ctx)

	repo, err := env.workspace.OpenExistingRepository(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			missing := newOutcome(statusSkipped, automation.ReasonRepositoryMissing)
			missing.repository = repositoryMissing
			missing.history = env.historyState()

			return nil, renderAutosaveResult(ctx, cmd, env, missing)
		}

		return nil, err
	}

	lock, err := automation.AcquireSaveLockNonBlocking(ctx, automation.SaveLockPath())
	if err != nil {
		closeErr := wrapCloseError(repo.Close())

		if errors.Is(err, automation.ErrSaveLockBusy) {
			busy := newOutcome(statusSkipped, reasonLockBusy)
			busy.history = env.historyState()

			return nil, errors.Join(renderAutosaveResult(ctx, cmd, env, busy), closeErr)
		}

		return nil, errors.Join(
			oops.In("cli").With("operation", "acquire_autosave_lock").Wrap(err),
			closeErr,
		)
	}

	return &heldStartupRestore{repo: repo, lock: lock}, nil
}

func restoreUnderLock(
	ctx context.Context,
	cmd *cobra.Command,
	env commandState,
	held *heldStartupRestore,
) error {
	return restoreUnderLockWithClaim(ctx, cmd, env, held, nil)
}

func restoreUnderLockWithClaim(
	ctx context.Context,
	cmd *cobra.Command,
	env commandState,
	held *heldStartupRestore,
	claim func() (bool, error),
) error {
	repo, lock := held.repo, held.lock

	settled, settleErr := engine.SettleDeadRestores(ctx, repo)
	if settleErr != nil {
		return errors.Join(
			oops.In("cli").With("operation", "settle_dead_restores").Wrap(settleErr),
			wrapCloseError(repo.Close()),
			lock.Release(),
		)
	}

	state, stateErr := automation.InspectStartupState(ctx, repo)
	if stateErr != nil {
		return errors.Join(
			oops.In("cli").With("operation", "inspect_startup_state").Wrap(stateErr),
			wrapCloseError(repo.Close()),
			lock.Release(),
		)
	}

	state.Abandoned = len(settled)

	state.Enabled = env.workspace.Config.Autosave.RestoreLastOnStart
	state.Practical = true

	admission := automation.EvaluateStartupRestore(state)
	if !admission.Allowed {
		var claimErr error
		if claim != nil {
			_, claimErr = claim()
		}

		return errors.Join(
			renderDeniedStartupRestore(ctx, cmd, env, admission, state, repo),
			claimErr,
			lock.Release(),
		)
	}

	if !awaitDesktopKeyring(ctx) {
		return renderDeferredStartupRestore(ctx, cmd, env, admission, state, repo, lock)
	}

	if claim != nil {
		claimed, claimErr := claim()
		if claimErr != nil || !claimed {
			return held.skip(ctx, cmd, env, claimErr)
		}
	}

	server, err := env.workspace.OpenTmux()
	if err != nil {
		return errors.Join(err, wrapCloseError(repo.Close()), lock.Release())
	}

	launches, err := app.TaskRestoreLaunches(env.workspace.Tasks, env.workspace.Config.Tasks)
	if err != nil {
		return errors.Join(err, wrapCloseError(repo.Close()), lock.Release())
	}

	result, restoreErr := engine.Restore(ctx, repo, server, engine.RestoreConfig{
		OperationID:       "",
		LeaseRoot:         env.workspace.LeaseRoot,
		Generation:        admission.Generation,
		Sessions:          nil,
		LaunchProcesses:   true,
		MissingWorkingDir: restore.MissingWorkingDirShell,
		OnCollision:       engine.CollisionPolicyDefault,
		Launches:          launches,
		LoginEnvironment:  app.LoginEnvironment(ctx),
	})

	closeErr := repo.Close()
	lockErr := lock.Release()

	if restoreErr != nil {
		return errors.Join(
			oops.In("cli").With("operation", "autosave_restore").Wrap(restoreErr),
			wrapCloseError(closeErr),
			lockErr,
		)
	}

	cmd.Annotations[clibase.AnnotationSuccessOwned] = "true"

	restored := newOutcome(string(result.Status), result.Reason)
	restored.attempt = result.OperationID
	restored.generation = result.Generation
	restored.snapshot = string(result.Status)
	restored.repository = env.repositoryState(ctx)
	restored.history = env.historyState()
	restored.abandoned = state.Abandoned
	restored.restore = &restoreCounts{
		restored: len(result.SessionsRestored),
		skipped:  result.SessionsSkipped,
	}

	renderErr := renderAutosaveResult(ctx, cmd, env, restored)

	return errors.Join(renderErr, wrapCloseError(closeErr), lockErr)
}

func renderDeferredStartupRestore(
	ctx context.Context,
	cmd *cobra.Command,
	env commandState,
	admission automation.RestoreAdmission,
	state automation.StartupState,
	repo *store.Repository,
	lock *automation.SaveLock,
) error {
	// awaitDesktopKeyring already logged the deferral.
	cmd.Annotations[clibase.AnnotationSuccessOwned] = "true"

	outcome := newOutcome(statusSkipped, reasonAwaitingLogin)
	outcome.generation = admission.Generation
	outcome.repository = repositoryFromState(state)
	outcome.history = env.historyState()
	outcome.abandoned = state.Abandoned

	return errors.Join(
		renderAutosaveResult(ctx, cmd, env, outcome),
		wrapCloseError(repo.Close()),
		lock.Release(),
	)
}

func renderDeniedStartupRestore(
	ctx context.Context,
	cmd *cobra.Command,
	env commandState,
	admission automation.RestoreAdmission,
	state automation.StartupState,
	repo *store.Repository,
) error {
	outcome := newOutcome(statusSkipped, admission.Reason)
	outcome.generation = admission.Generation
	outcome.repository = repositoryFromState(state)
	outcome.history = env.historyState()
	outcome.abandoned = state.Abandoned

	renderErr := renderAutosaveResult(ctx, cmd, env, outcome)
	closeErr := wrapCloseError(repo.Close())

	switch admission.Reason {
	case automation.ReasonRestoreDisabled, automation.ReasonRepositoryMissing:
		return errors.Join(renderErr, closeErr)
	default:
		refusal := clibase.NewExitError(
			clibase.ExitCodeGeneral,
			oops.In("cli").
				Code("startup_refused").
				With("operation", "restore_on_start", "reason", admission.Reason).
				Wrap(errors.Join(errAutosaveStartupRefused, startupRefusalCause(admission.Reason, state))),
		)

		return errors.Join(renderErr, refusal, closeErr)
	}
}

func startupRefusalCause(reason string, state automation.StartupState) error {
	switch reason {
	case automation.ReasonPendingOperation:
		return &automation.ActiveRestoresError{Operations: state.ActiveOperations}
	case automation.ReasonRecoveryRequired:
		return errStartupNeedsRecovery
	case automation.ReasonObservationOnly:
		return errStartupNothingSaved
	default:
		return nil
	}
}

func repositoryFromState(state automation.StartupState) string {
	switch {
	case state.RecoveryRequired:
		return repositoryRecovery
	case state.Generation == "":
		return repositoryEmpty
	default:
		return repositoryReady
	}
}

func resolveAutosaveSelection(
	ctx context.Context,
	cmd *cobra.Command,
	server *gotmux.Server,
) ([]gotmux.SessionID, error) {
	flags, _ := cmd.Flags().GetStringSlice("session")

	selected := make([]gotmux.SessionID, 0, len(flags))
	seen := make(map[string]bool, len(flags))

	for _, name := range flags {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}

		seen[name] = true
		selected = append(selected, gotmux.SessionID(name))
	}

	if len(selected) > 0 {
		return selected, nil
	}

	live, err := session.ListLive(ctx, server, "")
	if err != nil {
		return nil, oops.In("cli").With("operation", "list_live_sessions").Wrap(err)
	}

	hasSavable := false

	for _, item := range live {
		if model.ValidSessionName(model.Bytes(item.Name)) {
			hasSavable = true

			break
		}
	}

	if !hasSavable {
		return selected, nil
	}

	return []gotmux.SessionID{capture.AllSessions}, nil
}

func (h *heldStartupRestore) skip(
	ctx context.Context,
	cmd *cobra.Command,
	env commandState,
	err error,
) error {
	held := newOutcome(statusSkipped, reasonRestorePending)
	held.history = env.historyState()

	return errors.Join(
		renderAutosaveDegraded(ctx, cmd, env, held, err),
		wrapCloseError(h.repo.Close()),
		h.lock.Release(),
	)
}
