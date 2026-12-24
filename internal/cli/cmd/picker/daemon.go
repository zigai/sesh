//go:build linux || darwin

package picker

import (
	"context"
	"errors"
	"io"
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
	ipcSocketFlag             = "ipc-socket"
	popupCWDEnvironment       = "SESH_POPUP_CWD"
	popupTTYEnvironment       = "SESH_POPUP_TTY"
	daemonHandshakeTimeout    = 2 * time.Second
	daemonDialProbeTimeout    = 100 * time.Millisecond
	daemonSocketPermissions   = 0o600
	daemonResizeQueueSize     = 1
	daemonShutdownGraceDelay  = 60 * time.Second
	daemonForceCancelDelay    = 5 * time.Second
	daemonAcceptBackoffMin    = 50 * time.Millisecond
	daemonAcceptBackoffMax    = time.Second
	daemonAcceptBackoffFactor = 2
	taskPopupPruneInterval    = 30 * time.Second
	taskPopupPruneTimeout     = 5 * time.Second
	daemonCommandPrefixArgs   = 2
)

var (
	errPickerDaemonRunning    = errors.New("picker daemon is already running on socket")
	errPickerIPCSocketMissing = errors.New(
		"picker daemon requires XDG_RUNTIME_DIR or --ipc-socket",
	)
	errPickerIPCSocketNotValid = errors.New("picker IPC path already exists and is not a socket")
	errPopupSuperseded         = errors.New("picker popup superseded")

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

type activePopup struct {
	cancel context.CancelCauseFunc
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
	active    map[string]*activePopup

	//exhaustruct:optional
	pruneMu sync.Mutex
	//exhaustruct:optional
	lastPrune time.Time
	//exhaustruct:optional
	pruneEpisode logging.Episode

	//exhaustruct:optional
	shutdownGrace time.Duration
	//exhaustruct:optional
	wg sync.WaitGroup
	//exhaustruct:optional
	bgWG sync.WaitGroup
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
			clibase.AnnotationLiveIO:    annotationEnabled,
			clibase.AnnotationOperation: "daemon_picker",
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

	daemon, err := openPickerDaemon(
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

	defer func() {
		logPickerDegraded(ctx, "close_picker_daemon", "repository_close_failed",
			"picker daemon repository did not close cleanly", daemon.close())
	}()

	return daemon.serve(ctx)
}

func openPickerDaemon(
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
		active:        make(map[string]*activePopup),
	}, nil
}

func (d *pickerDaemon) serve(ctx context.Context) error {
	listener, err := listenPickerIPC(ctx, d.ipcSocket)
	if err != nil {
		return oops.In("cli").With("operation", "listen_picker_ipc").Wrap(err)
	}

	var removeSocketOnce sync.Once

	removeSocket := func() {
		removeSocketOnce.Do(func() {
			_ = os.Remove(d.ipcSocket)
		})
	}

	defer func() {
		_ = listener.Close()

		removeSocket()
	}()

	d.cache.warm(ctx)

	// Active popups keep running across daemon shutdown until the user finishes or the grace
	// period expires so service restarts (such as `just install`) do not close an open popup.
	sessionCtx, cancelSessions := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelSessions()

	watchCtx, stopWatch := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWatch()

	d.bgWG.Go(func() {
		d.cache.watchAgents(watchCtx)
	})
	d.bgWG.Go(func() {
		d.cache.runTitleRefresher(watchCtx)
	})

	go func() {
		<-ctx.Done()

		removeSocket()

		_ = listener.Close()
	}()

	logger := zerolog.Ctx(ctx)
	logger.Info().
		Str("component", "picker").
		Str("operation", "daemon_picker").
		Str("status", "started").
		Str("ipc_socket", d.ipcSocket).
		Msg("picker daemon listening")

	d.acceptConns(ctx, sessionCtx, listener)

	d.waitShutdown(ctx, cancelSessions)
	stopWatch()
	d.bgWG.Wait()

	logger.Info().
		Str("component", "picker").
		Str("operation", "daemon_picker").
		Str("status", "stopped").
		Msg("picker daemon stopped")

	return nil
}

func (d *pickerDaemon) acceptConns(
	ctx context.Context,
	sessionCtx context.Context,
	listener *net.UnixListener,
) {
	var (
		episode logging.Episode
		backoff time.Duration
	)

	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}

			if episode.Observe(err) {
				zerolog.Ctx(ctx).Warn().
					Str("component", "picker").
					Str("operation", "accept_picker_ipc").
					Str("status", "degraded").
					Str("reason", "accept_failed").
					Func(logging.Cause(err)).
					Msg("accept failed on picker daemon socket")
			}

			backoff = nextAcceptBackoff(backoff)
			if !waitAcceptBackoff(ctx, backoff) {
				return
			}

			continue
		}

		if episode.Observe(nil) {
			zerolog.Ctx(ctx).Info().
				Str("component", "picker").
				Str("operation", "accept_picker_ipc").
				Str("status", "recovered").
				Msg("picker daemon socket accepts connections again")
		}

		backoff = 0

		d.goRecovered(sessionCtx, "handle_picker_conn", func() {
			d.handleConn(sessionCtx, conn)
		})
	}
}

func (d *pickerDaemon) goRecovered(ctx context.Context, operation string, run func()) {
	d.wg.Go(func() {
		defer func() {
			if value := recover(); value != nil {
				err := recoveredPanic(operation, value)
				zerolog.Ctx(ctx).Error().
					Str("component", "picker").
					Str("operation", operation).
					Str("status", "failed").
					Str("reason", "panic").
					Func(logging.Cause(err)).
					Func(panicFields(err)).
					Msg("picker daemon recovered from a panic")
			}
		}()

		run()
	})
}

func (d *pickerDaemon) shutdownGraceDelay() time.Duration {
	if d.shutdownGrace > 0 {
		return d.shutdownGrace
	}

	return daemonShutdownGraceDelay
}

func (d *pickerDaemon) waitShutdown(ctx context.Context, cancelSessions context.CancelFunc) {
	done := make(chan struct{})

	go func() {
		defer close(done)

		d.wg.Wait()
	}()

	grace := d.shutdownGraceDelay()

	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-done:
		return
	case <-timer.C:
		cancelSessions()
		zerolog.Ctx(ctx).Warn().
			Str("component", "picker").
			Str("operation", "daemon_picker").
			Str("status", "degraded").
			Str("reason", "shutdown_timeout").
			Dur("grace", grace).
			Msg("picker daemon stopped before its popups finished")
	}

	forceTimer := time.NewTimer(daemonForceCancelDelay)
	defer forceTimer.Stop()

	select {
	case <-done:
	case <-forceTimer.C:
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
		logHelloFailure(ctx, err)

		return
	}

	_ = conn.SetReadDeadline(time.Time{})

	defer func() { _ = inFile.Close() }()
	defer func() { _ = outFile.Close() }()

	parsed, ok := d.acceptHello(ctx, hello)
	if !ok {
		writeDaemonFrame(ctx, conn, pickeripc.FrameFallback, nil)

		return
	}

	if parsed.taskPopup {
		d.handleTaskPopup(ctx, conn, hello, inFile)

		return
	}

	popupCtx, cancelPopup := context.WithCancelCause(ctx)
	defer cancelPopup(nil)

	clientName := envLookup(hello.Env, clientEnvironment)
	if clientName != "" {
		entry := &activePopup{cancel: cancelPopup}
		if previous := d.replaceClient(clientName, entry); previous != nil {
			previous.cancel(errPopupSuperseded)
		}

		defer d.releaseClient(clientName, entry)
	}

	if !writeDaemonFrame(ctx, conn, pickeripc.FrameReady, nil) {
		return
	}

	exitCode, exitSent := d.runPopupSession(
		ctx,
		popupCtx,
		cancelPopup,
		conn,
		hello,
		parsed,
		inFile,
		outFile,
		clientName,
	)
	if !exitSent {
		writeDaemonFrame(ctx, conn, pickeripc.FrameExit, pickeripc.EncodeExit(exitCode))
	}
}

func (d *pickerDaemon) handleTaskPopup(
	ctx context.Context,
	conn *net.UnixConn,
	hello pickeripc.Hello,
	inFile *os.File,
) {
	cfg, err := d.cache.loadConfig(ctx)
	if err != nil {
		logPickerDegraded(ctx, "daemon_task_popup_config", "config_load_failed",
			"failed to load config for daemon task popup; falling back", err)
		writeDaemonFrame(ctx, conn, pickeripc.FrameFallback, nil)

		return
	}

	server := d.resolveServer(ctx, hello.Env)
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
		outerDir = envLookup(hello.Env, popupCWDEnvironment)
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
			logPickerDegraded(ctx, "daemon_task_popup", "prepare_failed",
				"failed to prepare daemon task popup; falling back", err)
		}

		writeDaemonFrame(ctx, conn, pickeripc.FrameFallback, nil)

		return
	}

	payload, err := pickeripc.EncodeExec(pickeripc.ExecPlan{
		Argv: plan.Argv,
		Env:  plan.Env,
	})
	if err != nil {
		logPickerDegraded(ctx, "encode_task_popup_exec", "encode_failed",
			"failed to encode daemon task popup plan; falling back", err)
		writeDaemonFrame(ctx, conn, pickeripc.FrameFallback, nil)

		return
	}

	writeDaemonFrame(ctx, conn, pickeripc.FrameExec, payload)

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

	d.goRecovered(ctx, "prune_task_popups", func() {
		pruneCtx, cancel := context.WithTimeout(ctx, taskPopupPruneTimeout)
		defer cancel()

		err := local.PruneOrphanedPopups(pruneCtx, tmuxEnv)

		if ctx.Err() != nil {
			return
		}

		// A popup server that is not running has no orphaned popups to prune.
		if errors.Is(err, gotmux.ErrNoServer) {
			err = nil
		}

		d.observePrune(ctx, err)
	})
}

func (d *pickerDaemon) observePrune(ctx context.Context, err error) {
	d.pruneMu.Lock()
	changed := d.pruneEpisode.Observe(err)
	d.pruneMu.Unlock()

	if !changed {
		return
	}

	if err == nil {
		zerolog.Ctx(ctx).Info().
			Str("component", "picker").
			Str("operation", "prune_task_popups").
			Str("status", "recovered").
			Msg("orphaned task popups are pruned again")

		return
	}

	logPickerDegraded(ctx, "prune_task_popups", "prune_failed",
		"orphaned task popups were not pruned", err)
}

func (d *pickerDaemon) acceptHello(
	ctx context.Context,
	hello pickeripc.Hello,
) (daemonPopupArgs, bool) {
	if hello.BuildID != "" && d.buildID != "" && hello.BuildID != d.buildID {
		logHelloFallback(ctx, "build_id_mismatch")

		return daemonPopupArgs{}, false
	}

	parsed, ok := parseDaemonPopupArgs(hello.Args)
	if !ok {
		logHelloFallback(ctx, "unsupported_arguments")

		return daemonPopupArgs{}, false
	}

	if !d.matchesWorkspace(parsed, hello.Env) {
		logHelloFallback(ctx, "workspace_mismatch")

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
	popupCtx context.Context,
	cancelPopup context.CancelCauseFunc,
	conn *net.UnixConn,
	hello pickeripc.Hello,
	parsed daemonPopupArgs,
	inFile *os.File,
	outFile *os.File,
	clientName string,
) (byte, bool) {
	fields := popupFields(clientName, parsed.mode)
	server := d.resolveServer(ctx, hello.Env)
	reads := d.startInitialReads(popupCtx, server)

	workspace, state, err := d.preparePopupState(ctx, parsed.mode)
	if err != nil {
		reads.finish()

		if popupSuperseded(popupCtx) {
			return 0, false
		}

		logPopupFailure(ctx, "daemon_popup_state", "state_load_failed",
			"failed to prepare daemon popup state", fields, err)

		return 1, false
	}

	remote, err := d.resolveRemote(ctx, workspace.Config)
	if err != nil {
		reads.finish()

		if popupSuperseded(popupCtx) {
			return 0, false
		}

		logPopupFailure(ctx, "configure_remote_picker", "remote_config_failed",
			"failed to refresh daemon remote configuration", fields, err)

		return 1, false
	}

	cwd := envLookup(hello.Env, popupCWDEnvironment)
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
		reads,
	)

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

		if popupSuperseded(popupCtx) {
			return 0, false
		}

		logPopupFailure(ctx, "build_picker_model", "model_build_failed",
			"failed to build daemon picker model", fields, err)

		return 1, false
	}

	launchedAt := parsed.launchedAt
	if launchedAt <= 0 {
		launchedAt = hello.LaunchedAtUnixNano
	}

	if launchedAt > 0 {
		launched := time.Unix(0, launchedAt)
		if now := time.Now(); !launched.After(now) && now.Sub(launched) <= launchMaxAge {
			model.SetLaunchedAt(launched)
		}
	}

	model.SetGitCache(d.cache.gitCache)
	model.SetGHCache(d.cache.ghCache)
	model.SetPopupPane(svc.popupPane())

	if popupSuperseded(popupCtx) {
		stopWorkers()

		return d.finishSupersededPopup(ctx, conn, inFile, outFile, model, svc)
	}

	resizes := make(chan tea.WindowSizeMsg, daemonResizeQueueSize)
	go readIPCControlFrames(ctx, conn, resizes, func() { cancelPopup(nil) })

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

	superseded := popupSuperseded(popupCtx)
	if runErr != nil && !superseded {
		logPopupFailure(ctx, "run_picker_popup", "popup_failed",
			"daemon picker popup failed", fields, runErr)
	}

	stopWorkers()

	if superseded {
		return d.finishSupersededPopup(ctx, conn, inFile, outFile, finalModel, svc)
	}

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

func (d *pickerDaemon) finishSupersededPopup(
	ctx context.Context,
	conn *net.UnixConn,
	inFile *os.File,
	outFile *os.File,
	finalModel *tui.Model,
	svc *services,
) (byte, bool) {
	_ = inFile.Close()
	_ = outFile.Close()

	writeDaemonFrame(ctx, conn, pickeripc.FrameExit, pickeripc.EncodeExit(0))

	d.goRecovered(ctx, "finish_picker_popup", func() {
		defer finalModel.Close(ctx)

		if svc.initialReads != nil {
			svc.initialReads.finish()
		}
	})

	return 0, true
}

func popupSuperseded(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errPopupSuperseded)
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
	result := finalModel.Result()

	if !parsed.popupChild || (completed && result.Action == tui.ExitActionAttachRemote) {
		code := finishDirectPopup(
			ctx,
			inFile,
			outFile,
			finalModel,
			result,
			svc,
			state,
			popupFields(clientName, parsed.mode),
			completed,
			runErr,
		)

		return code, false
	}

	// Release the client's PTY descriptors before closing or notifying the C shim so tmux sees
	// immediate EOF when the shim exits.
	_ = inFile.Close()
	_ = outFile.Close()

	if completed && result.Action == tui.ExitActionSwitchSession && validPopupTarget(result.Target) {
		return d.finishDaemonSwitch(
			ctx,
			conn,
			finalModel,
			svc,
			workspace,
			state,
			parsed,
			clientName,
			result,
		)
	}

	return d.finishDaemonNonSwitch(
		ctx,
		conn,
		finalModel,
		result,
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
	result tui.Result,
) (byte, bool) {
	target := result.Target
	paneID := result.PaneID

	focus := svc.beginPickerFocus(ctx, clientName, target, paneID)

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

	writeDaemonFrame(ctx, conn, pickeripc.FrameExit, pickeripc.EncodeExit(code))

	if switchErr != nil {
		logPopupFailure(ctx, "switch_popup_client", "switch_failed",
			"daemon picker switch failed", popupFields(clientName, parsed.mode), switchErr)
	}

	views := svc.takeDeferredAgentViews()
	heights := changedPopupHeights(state, finalModel.FittingPopupHeights())

	d.goRecovered(ctx, "finish_picker_popup", func() {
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
			focus,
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
	result tui.Result,
	svc *services,
	workspace app.Workspace,
	state *session.State,
	parsed daemonPopupArgs,
	clientName string,
	completed bool,
	runErr error,
) (byte, bool) {
	replay := completed && result.Action == tui.ExitActionReplayKey

	project := ""
	if result.Action == tui.ExitActionOpenTaskProject {
		project = result.Project
	}

	originDetach := completed && result.Action == tui.ExitActionDetachOrigin
	needsExplicitClose := replay || (completed && project != "") || originDetach

	if needsExplicitClose {
		_ = closePopupByName(ctx, svc.server, clientName)
	}

	var detachErr error
	if originDetach {
		detachErr = svc.detachInvokingClient(ctx)
	}

	if replay {
		_ = replayPickerKey(ctx, svc.server, result.Key, clientName)
	}

	code := byte(0)
	if runErr != nil || detachErr != nil {
		code = 1
	}

	writeDaemonFrame(ctx, conn, pickeripc.FrameExit, pickeripc.EncodeExit(code))

	if detachErr != nil {
		logPopupFailure(ctx, "detach_picker_client", "detach_failed",
			"daemon picker could not detach the invoking client",
			popupFields(clientName, parsed.mode), detachErr)
	}

	views := svc.takeDeferredAgentViews()
	heights := changedPopupHeights(state, finalModel.FittingPopupHeights())

	d.goRecovered(ctx, "finish_picker_popup", func() {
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
		err := openHandoffTaskMenu(ctx, d.cmd, workspace.Config, project, popupRequest{
			socket: workspace.Socket,
			client: clientName,
			pane:   svc.currentPane,
			mode:   mode,
		}, d.remoteFactory)
		logPickerDegraded(ctx, "open_task_menu", "task_menu_failed",
			"task menu was not opened after the picker", err)
	}

	logPickerStateFailure(ctx, svc.recordPickerState(ctx, "", views, heights))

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
	focus *agents.PendingFocus,
	views []tui.AgentView,
	heights []session.PopupHeight,
	switchErr error,
) {
	defer finalModel.Close(ctx)

	cancelFocus := func() {
		logPickerDegraded(ctx, "cancel_agent_focus", "navigation_lock_failed",
			"agent navigation lock could not be taken or released", focus.Cancel(ctx))
	}
	defer cancelFocus()

	if svc.initialReads != nil {
		svc.initialReads.finish()
	}

	if switchErr != nil {
		cancelFocus()

		switchedName := ""
		if res.Outcome.Started {
			switchedName = res.Outcome.SessionName
		}

		logPickerStateFailure(ctx, svc.recordPickerState(ctx, switchedName, views, heights))

		return
	}

	viewPaneID := paneID
	if viewPaneID == "" {
		viewPaneID = target.ActivePaneID
	}

	if viewPaneID != "" {
		views = append(views, tui.AgentView{Session: target.HistoryIdentity(), PaneID: viewPaneID})
	}

	logPickerDegraded(ctx, "focus_picker_pane", "focus_failed",
		"could not finish agent pane navigation", recordPickerFocus(ctx, focus, res))

	logPickerStateFailure(ctx, svc.recordPickerState(ctx, res.Outcome.SessionName, views, heights))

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
		err := refreshPopupCommand(ctx, d.cmd, server, workspace, mode, client)
		logPickerDegraded(ctx, "refresh_popup_command", "refresh_failed",
			"picker popup command was not refreshed", err)
	}
}

func (d *pickerDaemon) preparePopupState(
	ctx context.Context,
	mode string,
) (app.Workspace, *session.State, error) {
	cfg, err := d.cache.loadConfig(ctx)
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

func (d *pickerDaemon) resolveServer(ctx context.Context, env []string) *gotmux.Server {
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
		logPickerDegraded(ctx, "open_tmux", "client_tmux_unavailable",
			"popup client tmux server could not be opened; using the daemon's", err)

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

func (d *pickerDaemon) startInitialReads(
	ctx context.Context,
	server *gotmux.Server,
) *initialReads {
	agentStore := d.cache.agentStore
	if _, ok := d.cache.cachedAgents(); ok {
		agentStore = nil
	}

	return startInitialReads(ctx, server, agentStore)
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
	reads *initialReads,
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
		initialReads:     reads,
		workflow:         local.Workflow(),
		actions:          action.Router{Local: local, Peer: remote.Peer, Origin: remote.Origin},
		local:            local,
		remote:           remote,
		deferredViews:    nil,
	}
	svc.bindOriginActions()

	return svc
}

func (d *pickerDaemon) replaceClient(name string, current *activePopup) *activePopup {
	d.clientsMu.Lock()
	defer d.clientsMu.Unlock()

	previous := d.active[name]
	d.active[name] = current

	return previous
}

func (d *pickerDaemon) releaseClient(name string, current *activePopup) {
	d.clientsMu.Lock()
	if d.active[name] == current {
		delete(d.active, name)
	}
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
	ctx context.Context,
	conn *net.UnixConn,
	resizes chan tea.WindowSizeMsg,
	cancel context.CancelFunc,
) {
	defer cancel()

	var resizeEpisode logging.Episode

	for {
		kind, payload, err := pickeripc.ReadFrame(conn)
		if err != nil {
			if !clientDisconnected(err) {
				logPickerDegraded(ctx, "read_picker_frame", "read_failed",
					"picker daemon stopped reading popup control frames", err)
			}

			return
		}

		if kind != pickeripc.FrameResize {
			continue
		}

		w, h, err := pickeripc.DecodeResize(payload)
		if err != nil {
			if resizeEpisode.Observe(err) {
				logPickerDegraded(ctx, "read_picker_frame", "invalid_resize",
					"picker daemon ignored an invalid resize frame", err)
			}

			continue
		}

		resizeEpisode.Observe(nil)

		if w > 0 && h > 0 {
			coalesceResize(resizes, tea.WindowSizeMsg{Width: int(w), Height: int(h)})
		}
	}
}

func finishDirectPopup(
	ctx context.Context,
	inFile *os.File,
	outFile *os.File,
	finalModel *tui.Model,
	result tui.Result,
	svc *services,
	state *session.State,
	fields func(*zerolog.Event),
	completed bool,
	runErr error,
) byte {
	var deferredErr error
	if completed {
		// Remote sessions and non-popup selections run directly in the popup's terminal.
		deferredErr = runPickerDeferred(ctx, inFile, outFile, outFile, result, svc)
		if deferredErr != nil {
			logPopupFailure(ctx, "run_picker_deferred", "deferred_action_failed",
				"daemon picker selection failed", fields, deferredErr)
		}
	}

	_ = inFile.Close()
	_ = outFile.Close()

	finalModel.Close(ctx)

	if svc.initialReads != nil {
		svc.initialReads.finish()
	}

	views := svc.takeDeferredAgentViews()
	heights := changedPopupHeights(state, finalModel.FittingPopupHeights())
	logPickerStateFailure(ctx, svc.recordPickerState(ctx, "", views, heights))

	if runErr != nil || deferredErr != nil {
		return 1
	}

	return 0
}

func clientDisconnected(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET)
}

func writeDaemonFrame(ctx context.Context, conn *net.UnixConn, kind byte, payload []byte) bool {
	err := pickeripc.WriteFrame(conn, kind, payload)
	if err == nil {
		return true
	}

	if clientDisconnected(err) {
		zerolog.Ctx(ctx).Debug().
			Str("component", "picker").
			Str("operation", "write_picker_frame").
			Str("status", "skipped").
			Str("reason", "client_disconnected").
			Int("frame", int(kind)).
			Func(logging.Cause(err)).
			Msg("popup client left before the picker daemon replied")

		return false
	}

	zerolog.Ctx(ctx).Warn().
		Str("component", "picker").
		Str("operation", "write_picker_frame").
		Str("status", "degraded").
		Str("reason", "write_failed").
		Int("frame", int(kind)).
		Func(logging.Cause(err)).
		Msg("picker daemon could not reply to the popup client")

	return false
}

func logHelloFailure(ctx context.Context, err error) {
	if errors.Is(err, io.EOF) {
		// Socket probes, such as a second daemon checking for a live one, close without a hello.
		zerolog.Ctx(ctx).Debug().
			Str("component", "picker").
			Str("operation", "read_picker_hello").
			Str("status", "skipped").
			Str("reason", "closed_before_hello").
			Msg("picker daemon connection closed before its hello")

		return
	}

	logPickerDegraded(ctx, "read_picker_hello", "invalid_hello",
		"picker daemon rejected a popup connection", err)
}

func logHelloFallback(ctx context.Context, reason string) {
	zerolog.Ctx(ctx).Debug().
		Str("component", "picker").
		Str("operation", "accept_picker_hello").
		Str("status", "skipped").
		Str("reason", reason).
		Msg("picker daemon returned the popup to the standalone picker")
}

func logPickerDegraded(
	ctx context.Context,
	operation string,
	reason string,
	message string,
	err error,
) {
	if err == nil {
		return
	}

	zerolog.Ctx(ctx).Warn().
		Str("component", "picker").
		Str("operation", operation).
		Str("status", "degraded").
		Str("reason", reason).
		Func(logging.Cause(err)).
		Msg(message)
}

func logPickerStateFailure(ctx context.Context, err error) {
	logPickerDegraded(ctx, "record_picker_state", "history_update_failed",
		"picker history was not recorded", err)
}

func popupFields(client string, mode string) func(*zerolog.Event) {
	return func(event *zerolog.Event) {
		if client != "" {
			event.Str("client", client)
		}

		if mode != "" {
			event.Str("mode", mode)
		}
	}
}

func logPopupFailure(
	ctx context.Context,
	operation string,
	reason string,
	message string,
	fields func(*zerolog.Event),
	err error,
) {
	logger := zerolog.Ctx(ctx)

	if errors.Is(err, context.Canceled) && !panicked(err) {
		logger.Info().
			Str("component", "picker").
			Str("operation", operation).
			Str("status", "canceled").
			Func(fields).
			Msg("daemon picker popup was canceled")

		return
	}

	if panicked(err) {
		reason = "panic"
	}

	logger.Error().
		Str("component", "picker").
		Str("operation", operation).
		Str("status", "failed").
		Str("reason", reason).
		Func(fields).
		Func(logging.Cause(err)).
		Func(panicFields(err)).
		Msg(message)
}

func nextAcceptBackoff(previous time.Duration) time.Duration {
	if previous <= 0 {
		return daemonAcceptBackoffMin
	}

	return min(previous*daemonAcceptBackoffFactor, daemonAcceptBackoffMax)
}

func waitAcceptBackoff(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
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
