package agent

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/spf13/cobra"
	"github.com/zigai/aht/v2/pkg/aht"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/cli/actioncli"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/work"
)

const (
	stateFlag        = "agent-state"
	workSyncInterval = 5 * time.Minute
)

type statusResultJSON struct {
	Total   int `json:"total"`
	Live    int `json:"live"`
	Waiting int `json:"waiting"`
	Failed  int `json:"failed"`
	Unread  int `json:"unread"`
	Idle    int `json:"idle"`
}

type recordingTracker struct {
	*agents.Tracker

	recorder *work.Recorder
	panes    *snapshotPaneCache

	//exhaustruct:optional
	mu sync.Mutex
	//exhaustruct:optional
	recordEpisode logging.Episode
}

type snapshotPaneCache struct {
	server *gotmux.Server
	styles agents.StyleController

	//exhaustruct:optional
	mu      sync.Mutex
	loaded  bool
	panes   []gotmux.PaneInfo
	clients []gotmux.ClientInfo
	err     error
}

func (c *snapshotPaneCache) ActivePanes(ctx context.Context) (map[string]agents.ActivePane, error) {
	panes, clients, err := c.load(ctx)
	if err != nil {
		return nil, oops.In("agents").Code("tmux_failed").With("operation", "list_panes").Wrap(err)
	}

	return agents.ActivePanesFromSnapshot(panes, clients), nil
}

func (c *snapshotPaneCache) SetWindowStyle(
	ctx context.Context,
	windowID string,
	style string,
) error {
	return c.styles.SetWindowStyle(ctx, windowID, style)
}

func (c *snapshotPaneCache) ClearWindowStyle(ctx context.Context, windowID string) error {
	return c.styles.ClearWindowStyle(ctx, windowID)
}

func (c *snapshotPaneCache) ClearOwned(ctx context.Context) error {
	return c.styles.ClearOwned(ctx)
}

func (c *snapshotPaneCache) failed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.loaded && c.err != nil
}

func (c *snapshotPaneCache) reset() {
	c.mu.Lock()
	c.loaded = false
	c.panes = nil
	c.clients = nil
	c.err = nil
	c.mu.Unlock()
}

func (c *snapshotPaneCache) load(
	ctx context.Context,
) ([]gotmux.PaneInfo, []gotmux.ClientInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.loaded {
		return c.panes, c.clients, c.err
	}

	result, err := c.server.Read(
		ctx,
		gotmux.ReadRequest{
			Panes: gotmux.PresentValue(gotmux.QueryOptions{
				Filter:      "",
				ExtraFields: []string{"window_active", task.OptionTask, "socket_path"},
			}),
			Clients: gotmux.PresentValue(gotmux.QueryOptions{
				Filter:      "",
				ExtraFields: []string{"window_id"},
			}),
		},
	)
	c.loaded = true
	c.panes = result.Panes
	c.clients = result.Clients
	c.err = err

	return c.panes, c.clients, err
}

func (c *snapshotPaneCache) windowPanes(ctx context.Context) (task.PaneTasks, error) {
	found := task.PaneTasks{Socket: "", TaskByPane: map[string]string{}}

	panes, _, err := c.load(ctx)
	if errors.Is(err, gotmux.ErrNoServer) {
		return found, nil
	}

	if err != nil {
		return found, oops.In("cli").With("operation", "list_task_panes").Wrap(err)
	}

	for _, pane := range panes {
		if path, _ := pane.Raw("socket_path"); len(path) > 0 {
			found.Socket = string(path)
		}

		if taskID, _ := pane.Raw(task.OptionTask); len(taskID) > 0 {
			found.TaskByPane[string(pane.ID)] = string(taskID)
		}
	}

	return found, nil
}

func NewCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Navigate between coding agents",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}

			return clibase.UnknownCommandError(cmd, args[0])
		},
		RunE: clibase.RequireSubcommand,
	}

	cmd.AddCommand(
		navigationCommand(action.AgentNext),
		navigationCommand(action.AgentLatest),
		navigationCommand(action.AgentWaiting),
		navigationCommand(action.AgentUnread),
		navigationCommand(action.AgentFailed),
		navigationCommand(action.AgentToggle),
		actioncli.Command(
			action.AgentBack,
			actioncli.Options[action.ReturnToAgent, action.FocusedPane]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(
			action.AgentFocus,
			actioncli.Options[action.FocusAgent, action.FocusedPane]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(
			action.AgentStop,
			actioncli.Options[action.StopAgent, action.StoppedAgent]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(
			action.AgentClose,
			actioncli.Options[action.CloseAgent, action.ClosedAgent]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(
			action.AgentWindowStatusClear,
			actioncli.Options[action.ClearWindowStatus, action.ClearedWindowStatus]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(
			action.AgentMerge,
			actioncli.Options[action.MergeAgentBranch, action.MergedAgentBranch]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(
			action.AgentResume,
			actioncli.Options[action.ResumeAgent, action.ResumedAgent]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		workCommand(action.AgentFinish),
		workCommand(action.AgentPin),
		workCommand(action.AgentUnpin),
		workCommand(action.AgentUnseen),
		workCommand(action.AgentSeen),
		workCommand(action.AgentLink),
		workCommand(action.AgentUnlink),
		newAgentStatusCommand(),
	)

	return cmd
}

func NewDaemonWindowStatusCommand() *cobra.Command {
	cmd := newAgentStatusRunCommand()
	cmd.Use = "agent-window-status"

	return cmd
}

func (t *recordingTracker) HandleSnapshot(ctx context.Context, sessions []aht.Session) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.panes != nil {
		t.panes.reset()
		defer t.panes.reset()
	}

	trackerErr := t.Tracker.HandleSnapshot(ctx, sessions)
	if t.panes != nil && t.panes.failed() {
		return trackerErr
	}

	t.record(ctx, sessions)

	return trackerErr
}

func (t *recordingTracker) ReconcileFocus(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.panes != nil {
		t.panes.reset()
		defer t.panes.reset()
	}

	return t.Tracker.ReconcileFocus(ctx)
}

func (t *recordingTracker) record(ctx context.Context, sessions []aht.Session) {
	err := t.recorder.Record(ctx, sessions)
	if ctx.Err() != nil || !t.recordEpisode.Observe(err) {
		return
	}

	if err != nil {
		zerolog.Ctx(ctx).Warn().
			Str("component", "work").
			Str("operation", "record_work").
			Str("status", "degraded").
			Str("reason", "record_failed").
			Func(logging.Cause(err)).
			Msg("agent work could not be recorded")

		return
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "work").
		Str("operation", "record_work").
		Str("status", "recovered").
		Msg("agent work recording recovered")
}

func workCommand(
	definition *action.Definition[action.ChangeWork, action.ChangedWork],
) *cobra.Command {
	return actioncli.Command(definition, actioncli.Options[action.ChangeWork, action.ChangedWork]{
		Operation:    "",
		SuccessOwned: false,
		Configure:    nil,
		Prepare:      nil,
		Frontend:     nil,
		Render:       nil,
	})
}

func navigationCommand(
	definition *action.Definition[action.NavigateAgents, action.FocusedPane],
) *cobra.Command {
	return actioncli.Command(
		definition,
		actioncli.Options[action.NavigateAgents, action.FocusedPane]{
			Operation:    "",
			SuccessOwned: false,
			Configure:    nil,
			Prepare:      nil,
			Frontend:     nil,
			Render:       nil,
		},
	)
}

func addAgentRegistryFlags(cmd *cobra.Command) {
	cmd.Flags().
		String(
			stateFlag,
			"",
			"AHT agent registry file [default: agent_status.store_path setting, else AHT's default registry]",
		)
}

func newAgentStatusCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "status",
		Short:       "Show coding agent attention summary",
		Long:        "Show coding agent attention summary across live sessions.",
		Args:        clibase.UsageArgs(cobra.NoArgs),
		RunE:        runAgentStatus,
		Annotations: map[string]string{clibase.AnnotationOperation: "status"},
	}

	addAgentRegistryFlags(cmd)
	clibase.AddJSONFlag(cmd)

	return cmd
}

func runAgentStatus(cmd *cobra.Command, _ []string) error {
	workspace, err := clibase.ResolveWorkspace(clibase.CommandContext(cmd), cmd)
	if err != nil {
		return err
	}

	summary, err := agents.Status(commandContextOrBackground(cmd), workspace.AgentStore)
	if err != nil {
		return oops.In("cli").With("operation", "agent_status").Wrap(err)
	}

	if clibase.JSONOutputEnabled(clibase.CommandContext(cmd), cmd) {
		return clibase.WriteJSONResult(cmd, statusResultJSON{
			Total:   summary.Total,
			Live:    summary.Live,
			Waiting: summary.Waiting,
			Failed:  summary.Failed,
			Unread:  summary.Unread,
			Idle:    summary.Idle,
		})
	}

	return clibase.WriteOutput(
		cmd,
		"Agents: %d live (waiting: %d, failed: %d, unread: %d, idle: %d)\n",
		summary.Live,
		summary.Waiting,
		summary.Failed,
		summary.Unread,
		summary.Idle,
	)
}

func newAgentStatusRunCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the agent window status tracker in the foreground",
		Long: "Run the realtime agent window status tracker until interrupted. " +
			"The tracker streams AHT state and styles tmux windows needing attention.",
		Args:        clibase.UsageArgs(cobra.NoArgs),
		RunE:        runAgentStatusRun,
		Annotations: map[string]string{clibase.AnnotationOperation: "agent_status_run"},
	}

	addAgentRegistryFlags(cmd)
	clibase.AddSocketFlag(cmd)
	cmd.Flags().BoolP("quiet", "q", false, "Silence informational log output")

	return cmd
}

func runAgentStatusRun(cmd *cobra.Command, _ []string) error {
	workspace, err := clibase.ResolveWorkspace(clibase.CommandContext(cmd), cmd)
	if err != nil {
		return err
	}

	server, err := workspace.OpenTmux()
	if err != nil {
		return err
	}

	cfg := workspace.Config
	quiet, _ := cmd.Flags().GetBool("quiet")
	resolved := cfg.AgentStatus

	styles := agents.NewTmuxStyleController(
		server,
		resolved.SetWindowStatusStyle,
		resolved.SetWindowStatusBellStyle,
	)
	paneCache := &snapshotPaneCache{
		server:  server,
		styles:  styles,
		loaded:  false,
		panes:   nil,
		clients: nil,
		err:     nil,
	}
	tracker := agents.NewTracker(paneCache, statusTrackerOptions(cfg, resolved))
	workStore := work.NewStore(workspace.Work)
	recorder := work.NewRecorder(workStore, paneCache.windowPanes)

	runtime, err := actioncli.OpenRuntime(cmd, cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(
		commandContextOrBackground(cmd),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	watchOptions := statusWatchOptions(ctx, resolved, quiet)
	if cmd.Flags().Changed("quiet") {
		watchOptions.Quiet = quiet
	}

	watchOptions.FocusServer = server

	syncCtx, stopSync := context.WithCancel(ctx)

	var syncing sync.WaitGroup

	syncing.Go(func() { work.SyncEvery(syncCtx, workStore, workSyncInterval) })
	syncing.Go(func() { runtime.Local.FinishMergedTasksEvery(syncCtx, workSyncInterval) })

	err = agents.RunStatusTracker(
		ctx,
		workspace.AgentSource(),
		&recordingTracker{Tracker: tracker, recorder: recorder, panes: paneCache},
		watchOptions,
		resolved.ClearOnShutdown,
	)

	stopSync()
	syncing.Wait()

	if err != nil {
		err = oops.In("cli").With("operation", "agent_status_run").Wrap(err)
	}

	return errors.Join(err, runtime.Close())
}

func statusTrackerOptions(
	cfg *config.Config,
	resolved config.AgentStatusConfig,
) agents.TrackerOptions {
	opts := agents.DefaultTrackerOptions()
	opts.Palette = cfg.ResolvedStatusStyles()
	opts.ActiveBypass = resolved.ActiveBypass
	opts.ClearFailedOnVisit = resolved.ClearFailedOnVisit

	return opts
}

func statusWatchOptions(
	ctx context.Context,
	resolved config.AgentStatusConfig,
	quiet bool,
) agents.WatchOptions {
	opts := agents.DefaultWatchOptions()
	opts.Quiet = quiet || resolved.Quiet

	if initial, ok := parseBackoff(ctx, "initial_backoff", resolved.InitialBackoff); ok {
		opts.InitialBackoff = initial
	}

	if maxBackoff, ok := parseBackoff(ctx, "max_backoff", resolved.MaxBackoff); ok {
		opts.MaxBackoff = maxBackoff
	}

	if resolved.BackoffFactor > 1 {
		opts.BackoffFactor = resolved.BackoffFactor
	}

	return opts
}

func parseBackoff(ctx context.Context, key string, value string) (time.Duration, bool) {
	backoff, err := time.ParseDuration(value)
	if err == nil && backoff > 0 {
		return backoff, true
	}

	if value == "" {
		return 0, false
	}

	event := zerolog.Ctx(ctx).Warn().
		Str("component", "agents").
		Str("operation", "watch_options").
		Str("status", "degraded").
		Str("reason", "invalid_backoff").
		Str("setting", "agent_status."+key).
		Str("value", value)
	if err != nil {
		event = event.Func(logging.Cause(err))
	}

	event.Msg("agent status backoff setting is invalid, using the default")

	return 0, false
}

func commandContextOrBackground(cmd *cobra.Command) context.Context {
	return clibase.CommandContext(cmd)
}
