//go:build linux || darwin

package picker

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/spf13/cobra"
	gotmux "github.com/zigai/gotmux/tmux"
	"golang.org/x/sync/singleflight"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/pickeripc"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/setup"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/tui"
)

const (
	ipcSocketFlag            = "ipc-socket"
	popupCwdEnvironment      = "SESH_POPUP_CWD"
	popupTTYEnvironment      = "SESH_POPUP_TTY"
	daemonHandshakeTimeout   = 2 * time.Second
	daemonDialProbeTimeout   = 100 * time.Millisecond
	daemonSocketPermissions  = 0o600
	daemonResizeQueueSize    = 1
	daemonShutdownGraceDelay = 5 * time.Second
	taskPopupPruneInterval   = 30 * time.Second
	taskPopupPruneTimeout    = 5 * time.Second
	daemonCommandPrefixArgs  = 2
)

var (
	errPickerDaemonRunning    = errors.New("picker daemon is already running on socket")
	errPickerIPCSocketMissing = errors.New(
		"picker daemon requires XDG_RUNTIME_DIR or --ipc-socket",
	)
	errPickerIPCSocketNotValid = errors.New("picker IPC path already exists and is not a socket")

	daemonBuildID string
)

type daemonPopupArgs struct {
	taskPopup        bool
	socket           string
	configPath       string
	noConfig         bool
	repository       string
	leaseRoot        string
	history          string
	agentState       string
	mode             string
	targetPane       string
	currentSessionID string
	launchedAt       int64
	popupChild       bool
	binding          bool
}

type daemonWorkspaceFlags struct {
	repository string
	leaseRoot  string
	history    string
	agentState string
}

type pickerDaemon struct {
	workspace     app.Workspace
	repository    *app.Repository
	remoteFactory RemoteFactory
	cache         *daemonCache
	ipcSocket     string
	configPath    string
	noConfig      bool
	flagOverrides daemonWorkspaceFlags
	envHome       map[string]string
	buildID       string
	cmd           *cobra.Command

	//exhaustruct:optional
	remoteMu     sync.Mutex
	remote       RemoteServices
	remoteCfgGen uint64

	//exhaustruct:optional
	serverMu sync.RWMutex
	server   *gotmux.Server
	tmuxEnv  string

	//exhaustruct:optional
	clientsMu sync.Mutex
	active    map[string]struct{}

	//exhaustruct:optional
	pruneMu sync.Mutex
	//exhaustruct:optional
	lastPrune time.Time

	//exhaustruct:optional
	wg sync.WaitGroup
}

func SetBuildID(id string) {
	daemonBuildID = id
}

func NewDaemonCommand(remote ...RemoteFactory) *cobra.Command {
	remoteFactory := firstPickerRemoteFactory(remote)
	cmd := &cobra.Command{
		Use:   "picker",
		Short: "Serve warm picker popups over a local Unix socket",
		Args:  clibase.UsageArgs(cobra.NoArgs),
		Annotations: map[string]string{
			clibase.AnnotationBackgroundLog: annotationEnabled,
			clibase.AnnotationLiveIO:        annotationEnabled,
			clibase.AnnotationOperation:     "daemon_picker",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPickerDaemon(clibase.CommandContext(cmd), cmd, remoteFactory)
		},
	}

	addPickerPathFlags(cmd)
	cmd.Flags().String(ipcSocketFlag, "", "Explicit path for the picker daemon Unix socket")

	return cmd
}

func singleflightGroup() singleflight.Group {
	return singleflight.Group{}
}

func runPickerDaemon(
	ctx context.Context,
	cmd *cobra.Command,
	remoteFactory RemoteFactory,
) error {
	workspace, err := clibase.ResolveWorkspace(ctx, cmd)
	if err != nil {
		return err
	}

	ipcSocket, _ := cmd.Flags().GetString(ipcSocketFlag)
	if ipcSocket == "" {
		ipcSocket = pickeripc.SocketPath("", workspace.Socket)
	}

	if ipcSocket == "" {
		return oops.In("cli").With("operation", "daemon_picker").Wrap(errPickerIPCSocketMissing)
	}

	configPath, _ := cmd.Flags().GetString("config")
	noConfig, _ := cmd.Flags().GetBool("no-config")

	daemon, err := newPickerDaemon(
		ctx,
		cmd,
		workspace,
		ipcSocket,
		configPath,
		noConfig,
		daemonBuildID,
		remoteFactory,
	)
	if err != nil {
		return err
	}

	defer func() { _ = daemon.close() }()

	return daemon.serve(ctx)
}

func newPickerDaemon(
	ctx context.Context,
	cmd *cobra.Command,
	workspace app.Workspace,
	ipcSocket string,
	configPath string,
	noConfig bool,
	buildID string,
	remoteFactory RemoteFactory,
) (*pickerDaemon, error) {
	server, err := workspace.OpenTmux()
	if err != nil {
		return nil, oops.In("cli").With("operation", "open_tmux").Wrap(err)
	}

	remote, err := configurePickerRemote(ctx, workspace.Config, workspace.Socket, remoteFactory)
	if err != nil {
		return nil, err
	}

	repository := app.NewRepository(workspace.Repository)
	agentStore := workspace.AgentSource()
	cache := newDaemonCache(workspace, configPath, noConfig, agentStore)

	flagOverrides := daemonWorkspaceFlags{
		repository: "",
		leaseRoot:  "",
		history:    "",
		agentState: "",
	}
	if cmd != nil {
		flagOverrides.repository, _ = cmd.Flags().GetString("repository")
		flagOverrides.leaseRoot, _ = cmd.Flags().GetString("lease-root")
		flagOverrides.history, _ = cmd.Flags().GetString("history")
		flagOverrides.agentState, _ = cmd.Flags().GetString("agent-state")
	}

	envHome := map[string]string{
		"HOME":            os.Getenv("HOME"),
		"XDG_CONFIG_HOME": os.Getenv("XDG_CONFIG_HOME"),
		"XDG_DATA_HOME":   os.Getenv("XDG_DATA_HOME"),
		"XDG_STATE_HOME":  os.Getenv("XDG_STATE_HOME"),
		"XDG_CACHE_HOME":  os.Getenv("XDG_CACHE_HOME"),
	}

	return &pickerDaemon{
		workspace:     workspace,
		repository:    repository,
		remoteFactory: remoteFactory,
		cache:         cache,
		ipcSocket:     ipcSocket,
		configPath:    configPath,
		noConfig:      noConfig,
		flagOverrides: flagOverrides,
		envHome:       envHome,
		buildID:       buildID,
		cmd:           cmd,
		remote:        remote,
		remoteCfgGen:  cache.configGen(),
		server:        server,
		tmuxEnv:       "",
		active:        make(map[string]struct{}),
	}, nil
}

func (d *pickerDaemon) serve(ctx context.Context) error {
	listener, err := listenPickerIPC(ctx, d.ipcSocket)
	if err != nil {
		return oops.In("cli").With("operation", "listen_picker_ipc").Wrap(err)
	}

	defer func() {
		_ = listener.Close()
		_ = os.Remove(d.ipcSocket)
	}()

	d.cache.warm(ctx)

	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()

	d.wg.Go(func() {
		d.cache.watchAgents(watchCtx)
	})

	go func() {
		<-ctx.Done()

		_ = listener.Close()
	}()

	zerolog.Ctx(ctx).Info().
		Str("component", "picker").
		Str("operation", "daemon_picker").
		Str("ipc_socket", d.ipcSocket).
		Str("tmux_socket", d.workspace.Socket).
		Msg("picker daemon listening")

	for {
		conn, acceptErr := listener.AcceptUnix()
		if acceptErr != nil {
			if ctx.Err() != nil || errors.Is(acceptErr, net.ErrClosed) {
				break
			}

			zerolog.Ctx(ctx).Warn().
				Str("component", "picker").
				Str("operation", "accept_picker_ipc").
				Func(logging.Cause(acceptErr)).
				Msg("accept failed on picker daemon socket")

			continue
		}

		d.wg.Go(func() {
			d.handleConn(ctx, conn)
		})
	}

	stopWatch()
	d.waitShutdown()

	return nil
}

func (d *pickerDaemon) waitShutdown() {
	done := make(chan struct{})

	go func() {
		defer close(done)

		d.wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(daemonShutdownGraceDelay):
	}
}

func (d *pickerDaemon) close() error {
	return d.repository.Close()
}

func (d *pickerDaemon) handleConn(ctx context.Context, conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()

	_ = conn.SetReadDeadline(time.Now().Add(daemonHandshakeTimeout))

	hello, inFile, outFile, err := pickeripc.ReadHello(conn)
	if err != nil {
		return
	}

	_ = conn.SetReadDeadline(time.Time{})

	defer func() { _ = inFile.Close() }()
	defer func() { _ = outFile.Close() }()

	parsed, ok := d.acceptHello(hello)
	if !ok {
		_ = pickeripc.WriteFrame(conn, pickeripc.FrameFallback, nil)

		return
	}

	if parsed.taskPopup {
		d.handleTaskPopup(ctx, conn, hello, inFile)

		return
	}

	clientName := envLookup(hello.Env, clientEnvironment)
	if clientName != "" && !d.acquireClient(clientName) {
		_ = pickeripc.WriteFrame(conn, pickeripc.FrameExit, pickeripc.EncodeExit(0))

		return
	}

	if clientName != "" {
		defer d.releaseClient(clientName)
	}

	if err := pickeripc.WriteFrame(conn, pickeripc.FrameReady, nil); err != nil {
		return
	}

	exitCode, exitSent := d.runPopupSession(ctx, conn, hello, parsed, inFile, outFile, clientName)
	if !exitSent {
		_ = pickeripc.WriteFrame(conn, pickeripc.FrameExit, pickeripc.EncodeExit(exitCode))
	}
}

func (d *pickerDaemon) handleTaskPopup(
	ctx context.Context,
	conn *net.UnixConn,
	hello pickeripc.Hello,
	inFile *os.File,
) {
	cfg, err := d.cache.loadConfig()
	if err != nil {
		zerolog.Ctx(ctx).Warn().
			Str("component", "picker").
			Str("operation", "daemon_task_popup_config").
			Func(logging.Cause(err)).
			Msg("failed to load config for daemon task popup; falling back")

		_ = pickeripc.WriteFrame(conn, pickeripc.FrameFallback, nil)

		return
	}

	server := d.resolveServer(hello.Env)
	tmuxEnv := envLookup(hello.Env, "TMUX")

	local := app.NewLocal(app.LocalOptions{
		Config:             cfg,
		Server:             server,
		Repository:         d.repository,
		LeaseRoot:          d.workspace.LeaseRoot,
		HistoryPath:        d.workspace.History,
		AgentSource:        d.cache.agentStore,
		Streams:            gotmux.Streams{In: nil, Out: nil, Err: nil},
		Source:             "picker",
		DeferSwitchHistory: false,
		TaskLedger:         d.workspace.Tasks,
		WorkState:          d.workspace.Work,
		WorktreeDir:        d.workspace.WorktreeDir,
	})

	outerDir := envLookup(hello.Env, task.PopupOuterDirEnv)
	if outerDir == "" {
		outerDir = envLookup(hello.Env, popupCwdEnvironment)
	}

	popupTTY := envLookup(hello.Env, popupTTYEnvironment)
	if popupTTY == "" {
		popupTTY = app.PopupClientTTY(ctx, inFile)
	}

	plan, err := local.PrepareTaskPopupExec(ctx, app.TaskPopupExecRequest{
		OuterSocket:        envLookup(hello.Env, task.PopupOuterSocketEnv),
		OuterClient:        envLookup(hello.Env, task.PopupOuterClientEnv),
		OuterSession:       envLookup(hello.Env, task.PopupOuterSessionEnv),
		OuterWindow:        envLookup(hello.Env, task.PopupOuterWindowEnv),
		OuterDir:           outerDir,
		OuterTerm:          envLookup(hello.Env, task.PopupOuterTermEnv),
		OuterTask:          envLookup(hello.Env, task.PopupOuterTaskEnv),
		PopupTTY:           popupTTY,
		TmuxEnv:            tmuxEnv,
		ClientEnv:          hello.Env,
		Width:              int(hello.Width),
		Height:             int(hello.Height),
		ExistingServerOnly: true,
	})
	if err != nil {
		// Fall back silently when the popup tmux server is not running yet so the
		// display-popup child starts it outside the picker daemon's service cgroup.
		if !errors.Is(err, gotmux.ErrNoServer) {
			zerolog.Ctx(ctx).Warn().
				Str("component", "picker").
				Str("operation", "daemon_task_popup").
				Func(logging.Cause(err)).
				Msg("failed to prepare daemon task popup; falling back")
		}

		_ = pickeripc.WriteFrame(conn, pickeripc.FrameFallback, nil)

		return
	}

	payload, err := pickeripc.EncodeExec(pickeripc.ExecPlan{
		Argv: plan.Argv,
		Env:  plan.Env,
	})
	if err != nil {
		_ = pickeripc.WriteFrame(conn, pickeripc.FrameFallback, nil)

		return
	}

	_ = pickeripc.WriteFrame(conn, pickeripc.FrameExec, payload)

	d.maybePruneTaskPopups(ctx, local, tmuxEnv)
}

func (d *pickerDaemon) maybePruneTaskPopups(
	ctx context.Context,
	local *app.Local,
	tmuxEnv string,
) {
	now := time.Now()

	d.pruneMu.Lock()

	if !d.lastPrune.IsZero() && now.Sub(d.lastPrune) < taskPopupPruneInterval {
		d.pruneMu.Unlock()

		return
	}

	d.lastPrune = now
	d.pruneMu.Unlock()

	d.wg.Go(func() {
		pruneCtx, cancel := context.WithTimeout(ctx, taskPopupPruneTimeout)
		defer cancel()

		_ = local.PruneOrphanedPopups(pruneCtx, tmuxEnv)
	})
}

func (d *pickerDaemon) acceptHello(hello pickeripc.Hello) (daemonPopupArgs, bool) {
	if hello.BuildID != "" && d.buildID != "" && hello.BuildID != d.buildID {
		return daemonPopupArgs{}, false
	}

	parsed, ok := parseDaemonPopupArgs(hello.Args)
	if !ok || !d.matchesWorkspace(parsed, hello.Env) {
		return daemonPopupArgs{}, false
	}

	return parsed, true
}

func (d *pickerDaemon) matchesWorkspace(parsed daemonPopupArgs, env []string) bool {
	if parsed.socket != "" && filepath.Clean(parsed.socket) != filepath.Clean(d.workspace.Socket) {
		return false
	}

	if parsed.noConfig != d.noConfig || parsed.configPath != d.configPath {
		return false
	}

	for key, daemonVal := range d.envHome {
		if reqVal := envLookup(env, key); reqVal != "" && reqVal != daemonVal {
			return false
		}
	}

	checks := []struct {
		requested string
		override  string
		resolved  string
	}{
		{parsed.repository, d.flagOverrides.repository, d.workspace.Repository},
		{parsed.leaseRoot, d.flagOverrides.leaseRoot, d.workspace.LeaseRoot},
		{parsed.history, d.flagOverrides.history, d.workspace.History},
		{parsed.agentState, d.flagOverrides.agentState, d.workspace.AgentStore},
	}
	for _, check := range checks {
		if check.requested == "" {
			if check.override != "" {
				return false
			}

			continue
		}

		if filepath.Clean(check.requested) != filepath.Clean(check.resolved) {
			return false
		}
	}

	return true
}

func (d *pickerDaemon) runPopupSession(
	ctx context.Context,
	conn *net.UnixConn,
	hello pickeripc.Hello,
	parsed daemonPopupArgs,
	inFile *os.File,
	outFile *os.File,
	clientName string,
) (byte, bool) {
	popupCtx, cancelPopup := context.WithCancel(ctx)
	defer cancelPopup()

	workspace, state, err := d.preparePopupState(parsed.mode)
	if err != nil {
		zerolog.Ctx(ctx).Error().
			Str("component", "picker").
			Str("operation", "daemon_popup_state").
			Func(logging.Cause(err)).
			Msg("failed to prepare daemon popup state")

		return 1, false
	}

	remote, err := d.resolveRemote(ctx, workspace.Config)
	if err != nil {
		zerolog.Ctx(ctx).Error().
			Str("component", "picker").
			Str("operation", "configure_remote_picker").
			Func(logging.Cause(err)).
			Msg("failed to refresh daemon remote configuration")

		return 1, false
	}

	server := d.resolveServer(hello.Env)

	cwd := envLookup(hello.Env, popupCwdEnvironment)
	if cwd == "" {
		cwd = envLookup(hello.Env, "PWD")
	}

	tmuxVars := gotmux.TmuxVars{
		TMUX:     envLookup(hello.Env, "TMUX"),
		TMUXPane: envLookup(hello.Env, "TMUX_PANE"),
	}
	svc := d.newPopupServices(
		workspace,
		server,
		remote,
		cwd,
		clientName,
		tmuxVars,
		parsed,
		inFile,
		outFile,
	)
	svc.startInitialReads(popupCtx)

	workerCtx, stopWorkers := context.WithCancel(popupCtx)
	defer stopWorkers()

	model, err := buildPickerModel(
		workerCtx,
		presentationPopup,
		workspace.Config,
		state,
		svc.TUIServices(),
	)
	if err != nil {
		svc.initialReads.finish()

		return 1, false
	}

	if parsed.launchedAt > 0 {
		launched := time.Unix(0, parsed.launchedAt)
		if now := time.Now(); !launched.After(now) && now.Sub(launched) <= launchMaxAge {
			model.SetLaunchedAt(launched)
		}
	}

	model.SetGitCache(d.cache.gitCache)

	resizes := make(chan tea.WindowSizeMsg, daemonResizeQueueSize)
	go readIPCControlFrames(conn, resizes, cancelPopup)

	profile, hasProfile := colorProfile(hello.Env)
	if !hasProfile {
		profile = colorprofile.Detect(outFile, hello.Env)
	}

	finalModel, runErr := runUVPopup(popupCtx, model, uvRunOptions{
		Input:   inFile,
		Output:  outFile,
		Env:     hello.Env,
		Width:   int(hello.Width),
		Height:  int(hello.Height),
		Profile: profile,
		Resizes: resizes,
	})

	stopWorkers()

	return d.finishDaemonPopup(
		ctx,
		conn,
		inFile,
		outFile,
		finalModel,
		svc,
		workspace,
		state,
		parsed,
		clientName,
		runErr,
	)
}

func (d *pickerDaemon) finishDaemonPopup(
	ctx context.Context,
	conn *net.UnixConn,
	inFile *os.File,
	outFile *os.File,
	finalModel *tui.Model,
	svc *services,
	workspace app.Workspace,
	state *session.State,
	parsed daemonPopupArgs,
	clientName string,
	runErr error,
) (byte, bool) {
	completed := runErr == nil && ctx.Err() == nil
	target, selected := finalModel.DeferredSwitchTarget()
	_, _, remoteAttach := finalModel.DeferredRemoteAttach()
	remoteAttach = completed && remoteAttach

	if !parsed.popupChild || remoteAttach {
		var deferredErr error
		if completed {
			// Remote sessions and non-popup selections run directly in the popup's terminal.
			deferredErr = runPickerDeferred(ctx, inFile, outFile, outFile, finalModel, svc)
		}

		_ = inFile.Close()
		_ = outFile.Close()

		finalModel.Close(ctx)

		if svc.initialReads != nil {
			svc.initialReads.finish()
		}

		views := svc.takeDeferredAgentViews()
		heights := changedPopupHeights(state, finalModel.FittingPopupHeights())
		_ = svc.recordPickerState(ctx, "", views, heights)

		if runErr != nil || deferredErr != nil {
			return 1, false
		}

		return 0, false
	}

	// Release the client's PTY descriptors before closing or notifying the C shim so tmux sees
	// immediate EOF when the shim exits.
	_ = inFile.Close()
	_ = outFile.Close()

	if completed && selected && validPopupTarget(target) {
		return d.finishDaemonSwitch(
			ctx,
			conn,
			finalModel,
			svc,
			workspace,
			state,
			parsed,
			clientName,
			target,
		)
	}

	return d.finishDaemonNonSwitch(
		ctx,
		conn,
		finalModel,
		svc,
		workspace,
		state,
		parsed,
		clientName,
		completed,
		runErr,
	)
}

func (d *pickerDaemon) finishDaemonSwitch(
	ctx context.Context,
	conn *net.UnixConn,
	finalModel *tui.Model,
	svc *services,
	workspace app.Workspace,
	state *session.State,
	parsed daemonPopupArgs,
	clientName string,
	target session.Session,
) (byte, bool) {
	paneID := finalModel.DeferredSwitchPane()

	var (
		navLock    *agents.NavigationLock
		navLockErr error
	)
	if paneID != "" {
		navLock, navLockErr = svc.acquireAgentNavigationLock(ctx, clientName)
	}

	res, switchErr := svc.workflow.SwitchPopupClient(ctx, session.PopupSwitchRequest{
		Target:          target,
		ClientName:      clientName,
		OriginSessionID: svc.currentSessionID,
		PaneID:          paneID,
	})
	if !res.PopupClosed {
		_ = closePopupByName(ctx, svc.server, clientName)
	}

	// Notify the C client immediately so tmux closes the popup before background history I/O.
	code := byte(0)
	if switchErr != nil {
		code = 1
	}

	_ = pickeripc.WriteFrame(conn, pickeripc.FrameExit, pickeripc.EncodeExit(code))

	views := svc.takeDeferredAgentViews()
	heights := changedPopupHeights(state, finalModel.FittingPopupHeights())

	d.wg.Go(func() {
		d.finishPopupBookkeeping(
			ctx,
			finalModel,
			svc,
			workspace,
			state,
			parsed,
			target,
			paneID,
			res,
			navLock,
			navLockErr,
			views,
			heights,
			switchErr,
		)
	})

	return code, true
}

func (d *pickerDaemon) finishDaemonNonSwitch(
	ctx context.Context,
	conn *net.UnixConn,
	finalModel *tui.Model,
	svc *services,
	workspace app.Workspace,
	state *session.State,
	parsed daemonPopupArgs,
	clientName string,
	completed bool,
	runErr error,
) (byte, bool) {
	replay := finalModel.ReplayKey()
	project := finalModel.TaskProject()
	originDetach := completed && finalModel.DeferredOriginDetach()
	needsExplicitClose := completed && (replay != "" || project != "" || originDetach)

	if needsExplicitClose {
		_ = closePopupByName(ctx, svc.server, clientName)
	}

	var detachErr error
	if originDetach {
		detachErr = svc.detachInvokingClient(ctx)
	}

	if completed && replay != "" {
		_ = replayPickerKey(ctx, svc.server, replay, clientName)
	}

	code := byte(0)
	if runErr != nil || detachErr != nil {
		code = 1
	}

	_ = pickeripc.WriteFrame(conn, pickeripc.FrameExit, pickeripc.EncodeExit(code))

	views := svc.takeDeferredAgentViews()
	heights := changedPopupHeights(state, finalModel.FittingPopupHeights())

	d.wg.Go(func() {
		d.finishNonSwitchBookkeeping(
			ctx,
			finalModel,
			svc,
			workspace,
			state,
			parsed.mode,
			clientName,
			completed,
			project,
			views,
			heights,
		)
	})

	return code, true
}

func (d *pickerDaemon) finishNonSwitchBookkeeping(
	ctx context.Context,
	finalModel *tui.Model,
	svc *services,
	workspace app.Workspace,
	state *session.State,
	mode string,
	clientName string,
	completed bool,
	project string,
	views []tui.AgentView,
	heights []session.PopupHeight,
) {
	defer finalModel.Close(ctx)

	if svc.initialReads != nil {
		svc.initialReads.finish()
	}

	if completed && project != "" {
		_ = openHandoffTaskMenu(ctx, d.cmd, workspace.Config, project, popupRequest{
			socket: workspace.Socket,
			client: clientName,
			pane:   svc.currentPane,
			mode:   mode,
		}, d.remoteFactory)
	}

	_ = svc.recordPickerState(ctx, "", views, heights)

	var emptyClient gotmux.ClientInfo
	d.refreshPopupCommandIfNeeded(
		ctx,
		svc.server,
		workspace,
		state,
		mode,
		clientName,
		emptyClient,
		heights,
	)
}

func (d *pickerDaemon) finishPopupBookkeeping(
	ctx context.Context,
	finalModel *tui.Model,
	svc *services,
	workspace app.Workspace,
	state *session.State,
	parsed daemonPopupArgs,
	target session.Session,
	paneID string,
	res session.PopupSwitchResult,
	navLock *agents.NavigationLock,
	navLockErr error,
	views []tui.AgentView,
	heights []session.PopupHeight,
	switchErr error,
) {
	defer finalModel.Close(ctx)
	defer func() {
		if navLock != nil {
			_ = navLock.Release(ctx)
		}
	}()

	if svc.initialReads != nil {
		svc.initialReads.finish()
	}

	if switchErr != nil {
		switchedName := ""
		if res.Outcome.Started {
			switchedName = res.Outcome.SessionName
		}

		_ = svc.recordPickerState(ctx, switchedName, views, heights)

		return
	}

	viewPaneID := paneID
	if viewPaneID == "" {
		viewPaneID = target.ActivePaneID
	}

	if viewPaneID != "" {
		views = append(views, tui.AgentView{Session: target.SemanticIdentity(), PaneID: viewPaneID})
	}

	if paneID != "" {
		_ = svc.recordFocusedAgentPaneLocked(ctx, navLock, navLockErr, target, paneID, res)
	}

	_ = svc.recordPickerState(ctx, res.Outcome.SessionName, views, heights)

	d.refreshPopupCommandIfNeeded(
		ctx,
		svc.server,
		workspace,
		state,
		parsed.mode,
		res.Outcome.Client,
		res.Client,
		heights,
	)
}

func (d *pickerDaemon) refreshPopupCommandIfNeeded(
	ctx context.Context,
	server *gotmux.Server,
	workspace app.Workspace,
	state *session.State,
	mode string,
	clientName string,
	client gotmux.ClientInfo,
	heights []session.PopupHeight,
) {
	needsRefresh := len(heights) > 0 || state.PopupDisplayMode != mode
	if !needsRefresh || d.cmd == nil {
		return
	}

	haveClient := client.Name != ""
	if !haveClient && clientName != "" {
		var err error

		client, err = popupClient(ctx, server, clientName)
		haveClient = err == nil
	}

	if haveClient {
		_ = refreshPopupCommand(ctx, d.cmd, server, workspace, mode, client)
	}
}

func (d *pickerDaemon) preparePopupState(mode string) (app.Workspace, *session.State, error) {
	cfg, err := d.cache.loadConfig()
	if err != nil {
		return app.Workspace{}, nil, err
	}

	state, err := d.cache.loadHistory()
	if err != nil {
		return app.Workspace{}, nil, err
	}

	if mode != "" {
		state.PopupDisplayMode = mode
	}

	workspace := d.workspace
	workspace.Config = cfg

	return workspace, state, nil
}

func (d *pickerDaemon) resolveServer(env []string) *gotmux.Server {
	tmuxEnv := envLookup(env, "TMUX")

	d.serverMu.RLock()
	server := d.server
	cachedEnv := d.tmuxEnv
	d.serverMu.RUnlock()

	if tmuxEnv == "" || tmuxEnv == cachedEnv {
		return server
	}

	resolved, err := tmuxserver.OpenWithEnv(d.workspace.Socket, tmuxEnv)
	if err != nil {
		return server
	}

	d.serverMu.Lock()
	d.server = resolved
	d.tmuxEnv = tmuxEnv
	d.serverMu.Unlock()

	return resolved
}

func (d *pickerDaemon) resolveRemote(
	ctx context.Context,
	cfg *config.Config,
) (RemoteServices, error) {
	cfgGen := d.cache.configGen()

	d.remoteMu.Lock()
	defer d.remoteMu.Unlock()

	if d.remoteCfgGen == cfgGen {
		return d.remote, nil
	}

	refreshed, err := configurePickerRemote(ctx, cfg, d.workspace.Socket, d.remoteFactory)
	if err != nil {
		return RemoteServices{}, err
	}

	d.remote = refreshed
	d.remoteCfgGen = cfgGen

	return refreshed, nil
}

func (d *pickerDaemon) newPopupServices(
	workspace app.Workspace,
	server *gotmux.Server,
	remote RemoteServices,
	workingDir string,
	clientName string,
	tmuxVars gotmux.TmuxVars,
	parsed daemonPopupArgs,
	inFile *os.File,
	outFile *os.File,
) *services {
	streams := gotmux.Streams{In: inFile, Out: outFile, Err: outFile}
	local := app.NewLocal(app.LocalOptions{
		Config:             workspace.Config,
		Server:             server,
		Repository:         d.repository,
		LeaseRoot:          workspace.LeaseRoot,
		HistoryPath:        workspace.History,
		AgentSource:        d.cache.agentStore,
		Streams:            streams,
		Source:             "picker",
		DeferSwitchHistory: true,
		TaskLedger:         workspace.Tasks,
		WorkState:          workspace.Work,
		WorktreeDir:        workspace.WorktreeDir,
	})

	svc := &services{
		workspace:        workspace,
		server:           server,
		workingDir:       workingDir,
		clientName:       clientName,
		tmuxVars:         tmuxVars,
		currentPane:      parsed.targetPane,
		currentSessionID: parsed.currentSessionID,
		popupChild:       parsed.popupChild,
		repository:       d.repository,
		agentStore:       d.cache.agentStore,
		sessionNames:     transcriptNameCache{restored: false, cache: nil},
		titles:           titleCache{restored: false, cache: nil, inflight: singleflight.Group{}},
		sharedNames:      &d.cache.sessionNames,
		sharedTitles:     &d.cache.titles,
		daemonCache:      d.cache,
		panes:            singleflight.Group{},
		initialReads:     nil,
		workflow:         local.Workflow(),
		actions:          action.Router{Local: local, Peer: remote.Peer, Origin: remote.Origin},
		local:            local,
		remote:           remote,
		deferredViews:    nil,
	}
	svc.bindOriginActions()

	return svc
}

func (d *pickerDaemon) acquireClient(name string) bool {
	d.clientsMu.Lock()
	defer d.clientsMu.Unlock()

	if _, busy := d.active[name]; busy {
		return false
	}

	d.active[name] = struct{}{}

	return true
}

func (d *pickerDaemon) releaseClient(name string) {
	d.clientsMu.Lock()
	delete(d.active, name)
	d.clientsMu.Unlock()
}

func listenPickerIPC(ctx context.Context, socketPath string) (*net.UnixListener, error) {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return nil, err
	}

	if err := removeStalePickerIPCSocket(ctx, socketPath); err != nil {
		return nil, err
	}

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return nil, err
	}

	if err := os.Chmod(socketPath, daemonSocketPermissions); err != nil {
		_ = listener.Close()
		_ = os.Remove(socketPath)

		return nil, err
	}

	return listener, nil
}

func removeStalePickerIPCSocket(ctx context.Context, socketPath string) error {
	info, err := os.Lstat(socketPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if info.Mode()&os.ModeSocket == 0 {
		return errPickerIPCSocketNotValid
	}

	dialer := net.Dialer{Timeout: daemonDialProbeTimeout}

	conn, dialErr := dialer.DialContext(ctx, "unix", socketPath)
	if dialErr == nil {
		_ = conn.Close()

		return errPickerDaemonRunning
	}

	if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, syscall.ENOENT) {
		return dialErr
	}

	if removeErr := os.Remove(
		socketPath,
	); removeErr != nil &&
		!errors.Is(removeErr, os.ErrNotExist) {
		return removeErr
	}

	return nil
}

func readIPCControlFrames(
	conn *net.UnixConn,
	resizes chan tea.WindowSizeMsg,
	cancel context.CancelFunc,
) {
	defer cancel()

	for {
		kind, payload, err := pickeripc.ReadFrame(conn)
		if err != nil {
			return
		}

		if kind == pickeripc.FrameResize {
			if w, h, decErr := pickeripc.DecodeResize(payload); decErr == nil && w > 0 && h > 0 {
				coalesceResize(resizes, tea.WindowSizeMsg{Width: int(w), Height: int(h)})
			}
		}
	}
}

func coalesceResize(ch chan tea.WindowSizeMsg, size tea.WindowSizeMsg) {
	select {
	case <-ch:
	default:
	}

	select {
	case ch <- size:
	default:
	}
}

func parseDaemonPopupArgs(args []string) (daemonPopupArgs, bool) {
	var parsed daemonPopupArgs

	if len(args) < daemonCommandPrefixArgs {
		return parsed, false
	}

	switch {
	case args[0] == "pick" && args[1] == "ui":
	case args[0] == "task" && args[1] == "popup-exec":
		parsed.taskPopup = true
	default:
		return parsed, false
	}

	for i := 2; i < len(args); i++ {
		name, value, hasEq := strings.Cut(args[i], "=")
		if assignDaemonPopupBool(&parsed, name, value, hasEq) {
			continue
		}

		if !hasEq {
			if i+1 >= len(args) {
				return parsed, false
			}

			i++
			value = args[i]
		}

		if !assignDaemonPopupFlag(&parsed, name, value) {
			return parsed, false
		}
	}

	return parsed, true
}

func assignDaemonPopupBool(parsed *daemonPopupArgs, name string, value string, hasEq bool) bool {
	boolVal := !hasEq || value == "true"

	switch name {
	case "--no-config":
		parsed.noConfig = boolVal
	case "--" + popupChildFlag:
		if parsed.taskPopup {
			return false
		}

		parsed.popupChild = boolVal
	case "--" + setup.BindingFlag:
		if parsed.taskPopup {
			return false
		}

		parsed.binding = boolVal
	default:
		return false
	}

	return true
}

func assignDaemonPopupFlag(parsed *daemonPopupArgs, name string, value string) bool {
	if !parsed.taskPopup && name == "--"+launchedAtFlag {
		ts, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return false
		}

		parsed.launchedAt = ts

		return true
	}

	targets := map[string]*string{
		"--socket":      &parsed.socket,
		"--config":      &parsed.configPath,
		"--repository":  &parsed.repository,
		"--lease-root":  &parsed.leaseRoot,
		"--history":     &parsed.history,
		"--agent-state": &parsed.agentState,
	}
	if !parsed.taskPopup {
		targets["--"+modeFlag] = &parsed.mode
		targets["--"+targetPaneFlag] = &parsed.targetPane
		targets["--"+sessionIDFlag] = &parsed.currentSessionID
	}

	dst, ok := targets[name]
	if !ok {
		return false
	}

	*dst = value

	return true
}
