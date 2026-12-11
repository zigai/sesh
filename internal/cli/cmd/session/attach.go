//go:build linux || darwin

package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/spf13/cobra"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/automation"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/snapshot/model"
	"github.com/zigai/sesh/internal/snapshot/store"
)

const (
	attachWaitPollInterval = 250 * time.Millisecond
	attachWaitTimeout      = 2 * time.Minute
	attachDefaultSession   = "main"
	attachFixedArgCount    = 6
)

var (
	errNoLiveSessions = errors.New(
		"no tmux sessions are running; create one with: tmux new-session -s main",
	)
	errExecTmux                 = errors.New("exec tmux")
	errAttachSocketFlagConflict = errors.New(
		"use --socket instead of passing -L or -S in --tmux-flag",
	)
)

type liveAttachSession struct {
	id               string
	name             string
	lastAttachedUnix int64
}

type attachReads struct {
	snapshot logging.Episode
	history  logging.Episode
	restore  logging.Episode
}

type attachOptions struct {
	explicit    string
	tmuxBinary  string
	tmuxFlags   []string
	noWait      bool
	printTarget bool
}

func NewAttachCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attach [session]",
		Short: "Wait for startup restore if needed and exec tmux attach-session",
		Long: "Wait for any in-progress startup restore, pick the most recently attached " +
			"tmux session (live, snapshot, history, main, or first), and exec tmux attach-session.",
		Args: clibase.UsageArgs(cobra.MaximumNArgs(1)),
		RunE: runAttach,
		Annotations: map[string]string{
			clibase.AnnotationOperation: "attach",
			clibase.AnnotationLiveIO:    "true",
		},
	}

	clibase.AddSocketFlag(cmd)
	cmd.Flags().String("repository", "", clibase.RepositoryFlagUsage)
	cmd.Flags().String("history", "", clibase.HistoryFlagUsage)
	cmd.Flags().String("tmux", "tmux", "Tmux executable to exec")
	cmd.Flags().StringArray("tmux-flag", nil, "Extra tmux client flag passed before attach-session")
	cmd.Flags().Bool("no-wait", false, "Do not wait for an in-progress startup restore")
	cmd.Flags().Bool("print-target", false, "Print the selected session name without execing tmux")

	return cmd
}

func runAttach(cmd *cobra.Command, args []string) error {
	ctx := clibase.CommandContext(cmd)

	workspace, err := clibase.ResolveWorkspace(ctx, cmd)
	if err != nil {
		return err
	}

	opts := readAttachOptions(cmd, args)
	if hasSocketFlag(opts.tmuxFlags) {
		return clibase.NewExitError(
			clibase.ExitCodeUsage,
			oops.In("cli").With("operation", "attach").Wrap(errAttachSocketFlagConflict),
		)
	}

	server, err := tmuxserver.Open(workspace.Socket)
	if err != nil {
		return oops.In("cli").With("operation", "attach").Wrap(err)
	}

	reads := &attachReads{
		snapshot: logging.Episode{},
		history:  logging.Episode{},
		restore:  logging.Episode{},
	}

	live, err := waitForAttachSessions(ctx, cmd, workspace, server, opts.noWait, reads)
	if err != nil {
		return err
	}

	snapSessions := reads.loadSnapshotSessions(ctx, workspace.Repository)
	historyEntries := reads.loadHistoryEntries(ctx, workspace.History)

	target, err := pickAttachTarget(opts.explicit, live, snapSessions, historyEntries)
	if err != nil {
		return oops.In("cli").With("operation", "attach").Wrap(err)
	}

	if opts.printTarget {
		return clibase.WriteOutput(cmd, "%s\n", target)
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "cli").
		Str("operation", "attach").
		Str("status", "ok").
		Str("session", target).
		Msg("handing off to tmux attach-session")

	return execTmuxAttach(opts.tmuxBinary, opts.tmuxFlags, workspace.Socket, target)
}

func (r *attachReads) loadSnapshotSessions(ctx context.Context, repoPath string) []model.Session {
	if repoPath == "" {
		return nil
	}

	repo, err := store.Open(ctx, repoPath)
	if err != nil {
		r.observe(ctx, &r.snapshot, "snapshot", err)

		return nil
	}
	defer func() { _ = repo.Close() }()

	manifest, err := repo.Current(ctx)
	if err != nil {
		r.observe(ctx, &r.snapshot, "snapshot", err)

		return nil
	}

	return manifest.Sessions
}

func (r *attachReads) loadHistoryEntries(
	ctx context.Context,
	historyPath string,
) []session.SwitchHistoryEntry {
	if historyPath == "" {
		return nil
	}

	state, err := session.NewService(session.ServiceDeps{FaultHook: nil}).LoadState(historyPath)
	if err != nil {
		r.observe(ctx, &r.history, "history", err)

		return nil
	}

	if state == nil {
		return nil
	}

	return state.SwitchHistory
}

func (r *attachReads) hasActiveRestore(ctx context.Context, repoPath string) bool {
	if repoPath == "" {
		return false
	}

	repo, err := store.OpenExisting(ctx, repoPath)
	if err != nil {
		r.observe(ctx, &r.restore, "restore_operations", err)

		return false
	}
	defer func() { _ = repo.Close() }()

	catalog, err := repo.Inspect(ctx)
	if err != nil {
		r.observe(ctx, &r.restore, "restore_operations", err)

		return false
	}

	return slices.ContainsFunc(catalog.Operations, func(op store.Operation) bool {
		return op.State == "active"
	})
}

func (r *attachReads) observe(
	ctx context.Context,
	episode *logging.Episode,
	source string,
	err error,
) {
	if ctx.Err() != nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, store.ErrUnavailable) {
		return
	}

	if !episode.Observe(err) {
		return
	}

	zerolog.Ctx(ctx).Warn().
		Str("component", "cli").
		Str("operation", "attach").
		Str("status", "degraded").
		Str("reason", "read_failed").
		Str("source", source).
		Func(logging.Cause(err)).
		Msg("attach target candidates could not be read")
}

func readAttachOptions(cmd *cobra.Command, args []string) attachOptions {
	explicit := ""
	if len(args) == 1 {
		explicit = args[0]
	}

	tmuxBin, _ := cmd.Flags().GetString("tmux")
	tmuxFlags, _ := cmd.Flags().GetStringArray("tmux-flag")
	noWait, _ := cmd.Flags().GetBool("no-wait")
	printTarget, _ := cmd.Flags().GetBool("print-target")

	return attachOptions{
		explicit:    explicit,
		tmuxBinary:  tmuxBin,
		tmuxFlags:   tmuxFlags,
		noWait:      noWait,
		printTarget: printTarget,
	}
}

func waitForAttachSessions(
	ctx context.Context,
	cmd *cobra.Command,
	workspace app.Workspace,
	server *gotmux.Server,
	noWait bool,
	reads *attachReads,
) ([]liveAttachSession, error) {
	live, err := listLiveAttachSessions(ctx, server)
	if err != nil {
		return nil, err
	}

	if noWait {
		return live, nil
	}

	deadline := time.Now().Add(attachWaitTimeout)
	announced := false

	for shouldWaitForRestore(ctx, workspace, live, reads) {
		if time.Now().After(deadline) {
			zerolog.Ctx(ctx).Warn().
				Str("component", "cli").
				Str("operation", "attach").
				Str("status", "degraded").
				Str("reason", "restore_wait_timeout").
				Dur("waited", attachWaitTimeout).
				Msg("startup restore still running, attaching without waiting further")

			break
		}

		if !announced {
			_, _ = fmt.Fprintln(
				cmd.ErrOrStderr(),
				"Waiting for sesh to restore your tmux sessions...",
			)
			announced = true
		}

		select {
		case <-ctx.Done():
			return nil, oops.In("cli").With("operation", "attach").Wrap(ctx.Err())
		case <-time.After(attachWaitPollInterval):
		}

		live, err = listLiveAttachSessions(ctx, server)
		if err != nil {
			return nil, err
		}
	}

	return live, nil
}

func shouldWaitForRestore(
	ctx context.Context,
	workspace app.Workspace,
	live []liveAttachSession,
	reads *attachReads,
) bool {
	if anyRestoreUnitActivating(ctx) {
		return true
	}

	if len(live) == 0 && workspace.Config.Autosave.RestoreLastOnStart &&
		len(reads.loadSnapshotSessions(ctx, workspace.Repository)) > 0 {
		return true
	}

	if autosaveLockBusy(ctx) &&
		(!hasAttachedHistory(live) || reads.hasActiveRestore(ctx, workspace.Repository)) {
		return true
	}

	return false
}

func hasAttachedHistory(live []liveAttachSession) bool {
	return slices.ContainsFunc(live, func(s liveAttachSession) bool {
		return s.lastAttachedUnix > 0
	})
}

func autosaveLockBusy(ctx context.Context) bool {
	lock, err := automation.TryAcquireSaveLock(ctx, automation.SaveLockPath())
	if err != nil {
		return errors.Is(err, automation.ErrSaveLockBusy)
	}

	_ = lock.Release()

	return false
}

func anyRestoreUnitActivating(ctx context.Context) bool {
	if runtime.GOOS != "linux" {
		return false
	}

	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return false
	}

	for _, unit := range []string{
		"sesh-tmux.service",
		"tmux.service",
		"sesh-restore.service",
		"tmux-restore.service",
	} {
		out, err := exec.CommandContext(
			ctx,
			systemctl,
			"--user",
			"show",
			"-p",
			"ActiveState",
			"--value",
			unit,
		).Output()
		if err == nil && strings.TrimSpace(string(out)) == "activating" {
			return true
		}
	}

	return false
}

func listLiveAttachSessions(
	ctx context.Context,
	server *gotmux.Server,
) ([]liveAttachSession, error) {
	sessions, err := server.SessionsWith(ctx, gotmux.QueryOptions{
		Filter:      "",
		ExtraFields: []string{"session_last_attached"},
	})
	if err != nil {
		if errors.Is(err, gotmux.ErrNoServer) {
			return nil, nil
		}

		return nil, oops.In("cli").With("operation", "attach").Wrap(err)
	}

	live := make([]liveAttachSession, 0, len(sessions))
	for _, info := range sessions {
		var ts int64

		if raw, ok := info.Raw("session_last_attached"); ok {
			if parsed, parseErr := strconv.ParseInt(
				strings.TrimSpace(string(raw)),
				10,
				64,
			); parseErr == nil &&
				parsed > 0 {
				ts = parsed
			}
		}

		live = append(live, liveAttachSession{
			id:               string(info.ID),
			name:             info.Name,
			lastAttachedUnix: ts,
		})
	}

	return live, nil
}

func pickAttachTarget(
	explicit string,
	live []liveAttachSession,
	snapshot []model.Session,
	history []session.SwitchHistoryEntry,
) (string, error) {
	if len(live) == 0 {
		return "", errNoLiveSessions
	}

	if explicit != "" {
		return matchExplicitSession(explicit, live)
	}

	liveByName := make(map[string]bool, len(live))
	for _, candidate := range live {
		liveByName[candidate.name] = true
	}

	if name := newestLiveSession(live); name != "" {
		return name, nil
	}

	if name := newestSnapshotSession(snapshot, liveByName); name != "" {
		return name, nil
	}

	if name := newestHistorySession(history, liveByName); name != "" {
		return name, nil
	}

	if liveByName[attachDefaultSession] {
		return attachDefaultSession, nil
	}

	return live[0].name, nil
}

func matchExplicitSession(explicit string, live []liveAttachSession) (string, error) {
	for _, candidate := range live {
		if candidate.name == explicit || candidate.id == explicit {
			return candidate.name, nil
		}
	}

	return "", session.ErrSessionNotFound
}

func newestLiveSession(live []liveAttachSession) string {
	var (
		bestName string
		bestTS   int64
	)

	for _, candidate := range live {
		if candidate.lastAttachedUnix > bestTS {
			bestTS = candidate.lastAttachedUnix
			bestName = candidate.name
		}
	}

	return bestName
}

func newestSnapshotSession(snapshot []model.Session, liveByName map[string]bool) string {
	var (
		bestName string
		bestTS   int64
	)

	for _, saved := range snapshot {
		name := string(saved.Name)
		if liveByName[name] && saved.LastAttachedUnix > bestTS {
			bestTS = saved.LastAttachedUnix
			bestName = name
		}
	}

	return bestName
}

func newestHistorySession(history []session.SwitchHistoryEntry, liveByName map[string]bool) string {
	var (
		bestName string
		bestTS   int64
	)

	for _, entry := range history {
		if entry.Session.Origin != string(session.OriginLocal) {
			continue
		}

		if liveByName[entry.Session.Name] && entry.LastSwitchUnix > bestTS {
			bestTS = entry.LastSwitchUnix
			bestName = entry.Session.Name
		}
	}

	return bestName
}

func execTmuxAttach(tmuxBin string, flags []string, socketPath string, target string) error {
	if tmuxBin == "" {
		tmuxBin = "tmux"
	}

	resolved, err := exec.LookPath(tmuxBin)
	if err != nil {
		return oops.In("cli").With("operation", "attach").Wrap(errors.Join(errExecTmux, err))
	}

	argv := make([]string, 0, len(flags)+attachFixedArgCount)
	argv = append(argv, resolved)
	argv = append(argv, flags...)

	if socketPath != "" {
		argv = append(argv, "-S", socketPath)
	}

	argv = append(argv, "attach-session", "-t", "="+target)

	if err := syscall.Exec(resolved, argv, os.Environ()); err != nil {
		return oops.In("cli").With("operation", "attach").Wrap(errors.Join(errExecTmux, err))
	}

	return nil
}

func hasSocketFlag(flags []string) bool {
	for _, flag := range flags {
		if flag == "-S" || flag == "-L" || strings.HasPrefix(flag, "-S") ||
			strings.HasPrefix(flag, "-L") {
			return true
		}
	}

	return false
}
