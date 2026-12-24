//go:build linux || darwin

package picker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/term"
	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/spf13/cobra"
	"github.com/zigai/aht/v2/pkg/aht"
	gotmux "github.com/zigai/gotmux/tmux"
	"golang.org/x/sync/errgroup"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/cli/actioncli"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/setup"
	"github.com/zigai/sesh/internal/tui"
)

const (
	presentationPopup presentation = iota
	presentationInline
	presentationFullscreen
)

const (
	annotationEnabled = "true"
	clientEnvironment = "SESH_TMUX_CLIENT"
	launchedAtFlag    = "launched-at"
	popupChildFlag    = "popup-child"
	targetPaneFlag    = "target-pane"
	sessionIDFlag     = "current-session-id"
	uiFlag            = "ui"
	modeFlag          = "mode"
	modeSnapshots     = "snapshots"
	snapshotPopupSize = "80%"
	uiAuto            = "auto"
	launchMaxAge      = time.Minute
)

const (
	popupTerminalMargin      = 2
	popupSeshMinWidth        = 40
	popupSeshMinHeight       = 12
	popupSeshDefaultWidth    = 96
	popupSeshDefaultHeight   = 24
	popupAgentsMinWidth      = 60
	popupAgentsMinHeight     = 14
	popupAgentsDefaultWidth  = 128
	popupAgentsDefaultHeight = 32
	popupPercentBase         = 100
	popupGrowthPercent       = 80
	renderFPS                = 120
)

const (
	nameCacheLimit       = 128
	nameReaders          = 8
	nameLineLimit        = 64 * 1024
	nameFileReadLimit    = 8 * 1024 * 1024
	nameRefreshReadLimit = 64 * 1024 * 1024
)

var (
	errPickerTerminalRequired = errors.New(
		"picker requires an interactive terminal",
	)
	errUnknownPickerPresentation = errors.New("unknown picker presentation")
	errInvalidPickerUI           = errors.New(
		"invalid picker ui: expected auto, popup, inline, or fullscreen",
	)
	errInvalidPickerMode = errors.New(
		"invalid picker mode: expected sesh, agents, or inbox",
	)
	errRemoteAttachUnavailable        = errors.New("remote attach is unavailable")
	errRemoteAttachCommandUnavailable = errors.New(
		"remote attach returned no terminal command",
	)
	_ term.File = terminalOutput{Writer: nil, fd: 0}
)

var DefaultPickerRemoteFactory RemoteFactory

type presentation uint8

type fileDescriptor interface {
	Fd() uintptr
}

type commandRuntime struct {
	workspace app.Workspace
	state     *session.State
}

type terminalOutput struct {
	io.Writer

	fd uintptr
}

type transcriptNameCache struct {
	restored bool
	//exhaustruct:optional
	mu    sync.Mutex
	cache map[string]sessionNameState
	//exhaustruct:optional
	saveEpisode logging.Episode
}

type sessionNameState struct {
	offset   int64
	name     string
	hasInfo  bool
	skipping bool
	stamp    sessionNameStamp
	stamped  bool
}

type sessionNameLoad struct {
	path   string
	state  sessionNameState
	agents []*session.AgentSession
}

type sessionInfo struct {
	Type string  `json:"type"`
	Name *string `json:"name"`
}

type invokingClientContextKey struct{}

type invokingClient struct {
	clientName string
	tmuxVars   gotmux.TmuxVars
}

func WithInvokingClient(
	ctx context.Context,
	clientName string,
	tmuxVars gotmux.TmuxVars,
) context.Context {
	return context.WithValue(ctx, invokingClientContextKey{}, invokingClient{
		clientName: clientName,
		tmuxVars:   tmuxVars,
	})
}

func InvokingTmuxVars(ctx context.Context) gotmux.TmuxVars {
	if _, tmuxVars, ok := invokingClientFromContext(ctx); ok {
		return tmuxVars
	}

	return gotmux.TmuxVars{TMUX: os.Getenv("TMUX"), TMUXPane: os.Getenv("TMUX_PANE")}
}

func HasInvokingTmuxClient(ctx context.Context) bool {
	if clientName, tmuxVars, ok := invokingClientFromContext(ctx); ok {
		return clientName != "" || tmuxVars.TMUX != ""
	}

	return os.Getenv("TMUX") != ""
}

func InvokingPickerClient(ctx context.Context, server *gotmux.Server) (gotmux.ClientInfo, error) {
	return invokingPickerClient(ctx, server)
}

func NewPickCommand(remote ...RemoteFactory) *cobra.Command {
	remoteFactory := firstPickerRemoteFactory(remote)
	cmd := &cobra.Command{
		Use:   "pick",
		Short: "Open the interactive session picker",
		Args:  clibase.UsageArgs(cobra.NoArgs),
		Annotations: map[string]string{
			clibase.AnnotationLiveIO:    annotationEnabled,
			clibase.AnnotationOperation: "picker",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			choice, _ := cmd.Flags().GetString(uiFlag)

			presentation, err := resolvePickerPresentation(choice, os.Getenv)
			if err != nil {
				return err
			}

			return runPickCommand(cmd.Context(), cmd, presentation, remoteFactory)
		},
	}

	cmd.Flags().SortFlags = false
	cmd.Flags().String(uiFlag, uiAuto, "Picker layout")
	clibase.SetFlagChoices(cmd, uiFlag, uiAuto, "popup", "inline", "fullscreen")
	addPickerModeFlag(cmd)
	addPickerPathFlags(cmd)

	cmd.AddCommand(
		newPickPopupCommand(remoteFactory),
		newPickUICommand(remoteFactory),
		newPickKeysUICommand(),
	)

	return cmd
}

func HasTerminal(cmd *cobra.Command) bool {
	return hasTerminal(cmd)
}

func ProgramOutput(output io.Writer) io.Writer {
	return programOutput(output)
}

func (o terminalOutput) Read([]byte) (int, error) { return 0, io.EOF }

func (o terminalOutput) Close() error { return nil }

func (o terminalOutput) Fd() uintptr { return o.fd }

func newPickUICommand(remoteFactory RemoteFactory) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "ui",
		Short:  "Run the session picker inside its popup",
		Hidden: true,
		Args:   clibase.UsageArgs(cobra.NoArgs),
		Annotations: map[string]string{
			clibase.AnnotationBackgroundLog: annotationEnabled,
			clibase.AnnotationLiveIO:        annotationEnabled,
			clibase.AnnotationOperation:     "picker",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := clibase.CommandContext(cmd)
			return runPickCommand(ctx, cmd, presentationPopup, remoteFactory)
		},
	}

	addPickerPathFlags(cmd)
	addPickerModeFlag(cmd)
	cmd.Flags().Bool(popupChildFlag, false, "Run as the program of a picker popup")
	cmd.Flags().Int64(launchedAtFlag, 0, "Popup launch time")
	cmd.Flags().String(targetPaneFlag, "", "Invoking tmux pane")
	cmd.Flags().String(sessionIDFlag, "", "Invoking tmux session ID")

	return cmd
}

func addPickerModeFlag(cmd *cobra.Command) {
	cmd.Flags().String(modeFlag, "", "Display mode to open in")
	clibase.SetFlagChoices(cmd, modeFlag, "sesh", "agents", "inbox")
}

func firstPickerRemoteFactory(values []RemoteFactory) RemoteFactory {
	if len(values) == 0 {
		return DefaultPickerRemoteFactory
	}

	return values[0]
}

func addPickerPathFlags(cmd *cobra.Command) {
	clibase.AddSocketFlag(cmd)
	cmd.Flags().String("repository", "", clibase.RepositoryFlagUsage)
	cmd.Flags().String("lease-root", "", clibase.LeaseRootFlagUsage)
	cmd.Flags().String("history", "", clibase.HistoryFlagUsage)
	cmd.Flags().
		String(
			"agent-state",
			"",
			"AHT agent registry file [default: agent_status.store_path setting, else AHT's default registry]",
		)
	clibase.SetFlagGroup(
		cmd,
		"Endpoint",
		"socket",
		"repository",
		"lease-root",
		"history",
		"agent-state",
	)
}

func remoteCLIError(operation string, err error) error {
	if err == nil {
		return nil
	}

	return oops.In("cli").With("operation", operation).Wrap(err)
}

func runPickCommand(
	ctx context.Context,
	cmd *cobra.Command,
	presentation presentation,
	remoteFactory RemoteFactory,
) error {
	var mode string

	if rawMode, _ := cmd.Flags().GetString(modeFlag); rawMode != "" {
		resolved, err := resolvePickerMode(rawMode)
		if err != nil {
			return err
		}

		mode = resolved
	}

	if !hasTerminal(cmd) {
		return clibase.NewExitError(clibase.ExitCodeUsage, errPickerTerminalRequired)
	}

	workspace, err := clibase.ResolveWorkspace(ctx, cmd)
	if err != nil {
		return err
	}

	return runPickerInteractive(ctx, cmd, presentation, workspace, mode, remoteFactory)
}

func resolvePickerMode(choice string) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(choice)); mode {
	case "sesh", "agents", "inbox":
		return mode, nil
	default:
		return "", clibase.NewExitError(clibase.ExitCodeUsage, errInvalidPickerMode)
	}
}

func resolvePickerPresentation(choice string, getenv func(string) string) (presentation, error) {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "", uiAuto:
		switch {
		case strings.TrimSpace(getenv("TMUX")) == "":
			return presentationFullscreen, nil
		case getenv("TMUX_POPUP") != "":
			return presentationPopup, nil
		default:
			return presentationInline, nil
		}
	case "popup":
		return presentationPopup, nil
	case "inline":
		return presentationInline, nil
	case "fullscreen":
		return presentationFullscreen, nil
	default:
		return 0, clibase.NewExitError(clibase.ExitCodeUsage, errInvalidPickerUI)
	}
}

func runPickerInteractive(
	ctx context.Context,
	cmd *cobra.Command,
	presentation presentation,
	workspace app.Workspace,
	mode string,
	remoteFactory RemoteFactory,
) error {
	var (
		state    *session.State
		stateErr error
		stateWG  sync.WaitGroup
	)

	stateWG.Go(func() {
		state, stateErr = session.NewHistoryStore(workspace.History).Load()
	})

	remote, err := configurePickerRemote(
		ctx,
		workspace.Config,
		workspace.Socket,
		remoteFactory,
	)
	if err != nil {
		stateWG.Wait()

		return err
	}

	services, err := openServices(ctx, workspace, actioncli.TerminalStreams(cmd), remote)
	if err != nil {
		stateWG.Wait()

		return err
	}

	services.currentPane = currentPane(cmd)
	services.popupChild, _ = cmd.Flags().GetBool(popupChildFlag)
	services.currentSessionID, _ = cmd.Flags().GetString(sessionIDFlag)
	services.startInitialReads(ctx)

	stateWG.Wait()

	if stateErr != nil {
		return errors.Join(
			oops.In("cli").With("operation", "load_history").Wrap(stateErr),
			services.Close(),
		)
	}

	if mode != "" {
		state.PopupDisplayMode = mode
	}

	runtime := commandRuntime{workspace: workspace, state: state}
	startMode := runtime.state.PopupDisplayMode

	// Workers stop when the program ends; joining them waits until the popup is closed.
	workerCtx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()

	model, err := buildPickerModel(
		workerCtx,
		presentation,
		runtime.workspace.Config,
		runtime.state,
		services.TUIServices(),
	)
	if err != nil {
		return errors.Join(
			oops.In("cli").With("operation", "construct_picker").Wrap(err),
			services.Close(),
		)
	}

	if launchedAt, ok := launchedAt(cmd, time.Now()); ok {
		model.SetLaunchedAt(launchedAt)
	}

	model.SetPopupPane(services.popupPane())

	finalModel, runErr := runPickerProgram(ctx, cmd, model, presentation)

	stopWorkers()

	return finishPickerInteractive(
		ctx, cmd, finalModel, services, runtime, startMode, remoteFactory, runErr,
	)
}

func launchedAt(cmd *cobra.Command, now time.Time) (time.Time, bool) {
	if cmd.Flags().Lookup(launchedAtFlag) == nil {
		return time.Time{}, false
	}

	nanos, err := cmd.Flags().GetInt64(launchedAtFlag)
	if err != nil || nanos <= 0 {
		return time.Time{}, false
	}

	launchedAt := time.Unix(0, nanos)
	if launchedAt.After(now) || now.Sub(launchedAt) > launchMaxAge {
		return time.Time{}, false
	}

	return launchedAt, true
}

func finishPickerInteractive(
	ctx context.Context,
	cmd *cobra.Command,
	finalModel *tui.Model,
	services *services,
	runtime commandRuntime,
	startMode string,
	remoteFactory RemoteFactory,
	runErr error,
) error {
	if runErr != nil {
		runErr = oops.In("cli").With("operation", "run_picker").Wrap(runErr)
	}

	completed := runErr == nil && ctx.Err() == nil
	result := finalModel.Result()

	var (
		handoff    popupHandoff
		handoffErr error
	)

	if services.popupChild && ctx.Err() == nil {
		handoff, handoffErr = finishPopupPicker(
			ctx,
			cmd,
			finalModel,
			result,
			services,
			runtime.workspace,
			runtime.state,
			startMode,
			completed,
		)
	}

	var openHandoffErr error
	if services.popupChild {
		openHandoffErr = handoff.open(
			ctx,
			cmd,
			runtime.workspace.Config,
			remoteFactory,
		)
	}

	finalModel.Close(ctx)

	var deferredErr error
	if completed && !services.popupChild {
		deferredErr = runPickerDeferred(
			ctx,
			cmd.InOrStdin(),
			cmd.OutOrStdout(),
			cmd.ErrOrStderr(),
			result,
			services,
		)
	}

	return errors.Join(
		runErr,
		handoffErr,
		openHandoffErr,
		deferredErr,
		services.Close(),
	)
}

func configurePickerRemote(
	ctx context.Context,
	cfg *config.Config,
	socketPath string,
	remoteFactory RemoteFactory,
) (RemoteServices, error) {
	if remoteFactory == nil {
		return RemoteServices{Remote: nil, Peer: nil, OriginBridge: nil, Origin: nil}, nil
	}

	remote, err := remoteFactory(ctx, cfg, socketPath)
	if err != nil {
		return RemoteServices{}, oops.In("cli").
			With("operation", "configure_remote_picker").
			Wrap(err)
	}

	return remote, nil
}

func hasTerminal(cmd *cobra.Command) bool {
	input, inputOK := cmd.InOrStdin().(fileDescriptor)
	output, outputOK := cmd.OutOrStdout().(fileDescriptor)

	return inputOK && outputOK && term.IsTerminal(input.Fd()) && term.IsTerminal(output.Fd())
}

func currentPane(cmd *cobra.Command) string {
	if flag := cmd.Flags().Lookup(targetPaneFlag); flag != nil {
		pane, _ := cmd.Flags().GetString(targetPaneFlag)
		if pane != "" {
			return pane
		}
	}

	return os.Getenv("TMUX_PANE")
}

func applyClientDimensionOverrides(caller action.Caller, client *gotmux.ClientInfo) {
	if width, err := strconv.Atoi(caller.Width); err == nil && width > 0 {
		client.Width = width
	}

	if height, err := strconv.Atoi(caller.Height); err == nil && height > 0 {
		client.Height = height
	}
}

func resolvePopupClient(
	ctx context.Context,
	caller action.Caller,
	server *gotmux.Server,
) (gotmux.ClientInfo, error) {
	targetClient := caller.Client
	if targetClient == "" {
		targetClient = os.Getenv(clientEnvironment)
	}

	clients, err := listPopupClients(ctx, caller, server)
	if err != nil {
		return gotmux.ClientInfo{}, err
	}

	if targetClient != "" {
		return selectNamedPopupClient(clients, targetClient, caller)
	}

	var eligible []gotmux.ClientInfo

	for _, c := range clients {
		if !c.Control {
			eligible = append(eligible, c)
		}
	}

	if len(eligible) == 0 {
		return gotmux.ClientInfo{}, session.ErrInvokingClientUnavailable
	}

	if len(eligible) == 1 {
		applyClientDimensionOverrides(caller, &eligible[0])

		return eligible[0], nil
	}

	invoked, err := invokingPickerClient(ctx, server)
	if err != nil {
		return gotmux.ClientInfo{}, err
	}

	applyClientDimensionOverrides(caller, &invoked)

	return invoked, nil
}

func listPopupClients(
	ctx context.Context,
	caller action.Caller,
	server *gotmux.Server,
) ([]gotmux.ClientInfo, error) {
	var (
		clients []gotmux.ClientInfo
		err     error
	)

	if caller.Session != "" && !strings.HasPrefix(caller.Session, "$") {
		clients, err = server.ClientsWith(ctx, gotmux.QueryOptions{
			ExtraFields: []string{"session_name"},
			Filter:      "",
		})
	} else {
		clients, err = server.Clients(ctx)
	}

	if err != nil {
		return nil, remoteCLIError("list_picker_clients", err)
	}

	return clients, nil
}

func selectNamedPopupClient(
	clients []gotmux.ClientInfo,
	targetClient string,
	caller action.Caller,
) (gotmux.ClientInfo, error) {
	for _, c := range clients {
		if string(c.Name) == targetClient && !c.Control {
			applyClientDimensionOverrides(caller, &c)

			return c, nil
		}
	}

	return gotmux.ClientInfo{}, session.ErrInvokingClientUnavailable
}

func openPickerPopup(
	ctx context.Context,
	cmd *cobra.Command,
	workspace app.Workspace,
	caller action.Caller,
	mode string,
	launchedAt time.Time,
) error {
	var (
		state    *session.State
		stateErr error
		stateWG  sync.WaitGroup
	)

	stateWG.Go(func() {
		state, stateErr = session.NewHistoryStore(workspace.History).Load()
	})

	server, err := tmuxserver.OpenInteractive(workspace.Socket)
	if err != nil {
		stateWG.Wait()

		return oops.In("cli").With("operation", "open_tmux").Wrap(err)
	}

	executable, err := os.Executable()
	if err != nil {
		stateWG.Wait()

		return oops.In("cli").With("operation", "resolve_executable").Wrap(err)
	}

	client, err := resolvePopupClient(ctx, caller, server)
	if err != nil {
		stateWG.Wait()

		return oops.In("cli").With("operation", "resolve_popup_client").Wrap(err)
	}

	originSessionID, present := client.SessionID.Get()
	if !present || originSessionID == "" {
		stateWG.Wait()

		return session.ErrInvokingClientUnavailable
	}

	if err := checkPopupClientSession(
		ctx,
		server,
		client,
		caller.Session,
		string(originSessionID),
	); err != nil {
		stateWG.Wait()

		return err
	}

	stateWG.Wait()

	if stateErr != nil {
		return oops.In("cli").With("operation", "load_history").Wrap(stateErr)
	}

	if mode != "" {
		state.PopupDisplayMode = mode
	}

	runtime := commandRuntime{workspace: workspace, state: state}

	targetPane := resolvePickerTargetPane(ctx, server, client, caller.Pane)

	saveDone := make(chan error, 1)

	go func() {
		saveDone <- savePopupCommand(
			ctx, cmd, server, runtime.workspace, runtime.state, mode, executable, client,
		)
	}()

	width, height := popupDimensions(
		runtime.workspace.Config,
		runtime.state,
		gotmux.Size{Width: client.Width, Height: client.Height},
	)
	popupArgs := popupArguments(
		cmd,
		runtime.workspace.Socket,
		string(originSessionID),
		targetPane,
		mode,
		launchedAt,
	)
	execArgs := popupProgramArgs(executable, runtime.workspace.Socket, mode, popupArgs)
	options := popupOptions(
		gotmux.Exec(execArgs[0], execArgs[1:]...),
		width,
		height,
		runtime.workspace.Config.Theme.Background,
	)

	options.TmuxEnv = map[string]string{clientEnvironment: string(client.Name)}

	popupErr := client.Handle().Popup(ctx, options)
	saveErr := <-saveDone

	if popupErr != nil {
		if popupAlreadyOpen(popupErr) {
			return saveErr
		}

		return errors.Join(
			oops.In("cli").With("operation", "open_picker_popup").Wrap(popupErr),
			saveErr,
		)
	}

	return saveErr
}

func popupAlreadyOpen(err error) bool {
	command, ok := errors.AsType[*gotmux.CommandError](err)

	// tmux refuses a popup while one is up, which a repeated or held picker key produces.
	return ok && bytes.Contains(command.Result.Stderr, []byte("already has a modal pane"))
}

func popupOptions(
	program gotmux.Program,
	width string,
	height string,
	background string,
) gotmux.PopupOptions {
	var opts gotmux.PopupOptions

	opts.Program = program
	opts.Width = width
	opts.Height = height
	opts.Borderless = true

	bg := strings.TrimSpace(background)
	switch {
	case bg == "":
		opts.Style = "bg=#000000"
	case strings.EqualFold(bg, "default"):
		opts.Style = ""
	default:
		opts.Style = "bg=" + bg
	}

	opts.X = "C"
	opts.Y = "C"
	opts.CloseOnExit = true

	return opts
}

func popupArguments(
	cmd *cobra.Command,
	socketPath string, sessionID string, paneID string, mode string,
	launchedAt time.Time,
) []string {
	if mode == modeSnapshots {
		return slices.Concat(
			[]string{"snapshot", "restore", "--pick", "--socket", socketPath},
			forwardedConfigFlags(cmd),
		)
	}

	if mode == modeKeys {
		return keysPopupArguments(cmd, socketPath, paneID)
	}

	arguments := []string{
		"pick", "ui", "--socket", socketPath, "--" + setup.BindingFlag, "--" + popupChildFlag,
	}

	if mode != "" {
		arguments = append(arguments, "--"+modeFlag, mode)
	}

	if !launchedAt.IsZero() {
		arguments = append(
			arguments,
			"--"+launchedAtFlag,
			strconv.FormatInt(launchedAt.UnixNano(), 10),
		)
	}

	if paneID != "" {
		arguments = append(arguments, "--"+targetPaneFlag, paneID)
	}

	if sessionID != "" {
		arguments = append(arguments, "--"+sessionIDFlag, sessionID)
	}

	return append(arguments, forwardedConfigFlags(cmd)...)
}

func popupDimensions(
	cfg *config.Config,
	state *session.State,
	available gotmux.Size,
) (string, string) {
	if state != nil {
		switch strings.ToLower(strings.TrimSpace(state.PopupDisplayMode)) {
		case modeSnapshots:
			return snapshotPopupSize, snapshotPopupSize
		case modeKeys:
			return adaptivePickerPopupDimensions(
				keysPopupPct,
				keysPopupPct,
				available,
				gotmux.Size{Width: keysMinWidth, Height: keysMinHgt},
				gotmux.Size{Width: popupAgentsDefaultWidth, Height: popupAgentsDefaultHeight},
			)
		}
	}

	mode := effectivePickerPopupMode(cfg, state)
	agentsMode := mode != "sesh"
	width, height := cfg.Popup.SeshWidth, cfg.Popup.SeshHeight

	if agentsMode {
		width, height = cfg.Popup.AgentsWidth, cfg.Popup.AgentsHeight
	}

	useAgentsBounds := agentsMode

	for _, mode := range cfg.Settings.DisplayModes {
		mode = strings.ToLower(strings.TrimSpace(mode))
		useAgentsBounds = useAgentsBounds || mode == "agents" || mode == "inbox"
	}

	minimum := gotmux.Size{Width: popupSeshMinWidth, Height: popupSeshMinHeight}
	fallback := gotmux.Size{Width: popupSeshDefaultWidth, Height: popupSeshDefaultHeight}

	if useAgentsBounds {
		minimum = gotmux.Size{Width: popupAgentsMinWidth, Height: popupAgentsMinHeight}
		fallback = gotmux.Size{Width: popupAgentsDefaultWidth, Height: popupAgentsDefaultHeight}
	}

	width, height = adaptivePickerPopupDimensions(width, height, available, minimum, fallback)

	if state != nil {
		height = grownPopupHeight(height, state.PopupHeight(mode), available.Height)
	}

	return width, height
}

func grownPopupHeight(height string, fitting int, available int) string {
	current, err := strconv.Atoi(height)
	if err != nil || fitting <= current || available <= 0 {
		return height
	}

	limit := min(available*popupGrowthPercent/popupPercentBase, available-popupTerminalMargin)

	return strconv.Itoa(max(current, min(fitting, limit)))
}

func effectivePickerPopupMode(cfg *config.Config, state *session.State) string {
	selected := "sesh"

	if state != nil {
		switch persisted := strings.ToLower(strings.TrimSpace(state.PopupDisplayMode)); persisted {
		case "agents", "inbox":
			selected = persisted
		}
	}

	for _, mode := range cfg.Settings.DisplayModes {
		if strings.EqualFold(strings.TrimSpace(mode), selected) {
			return selected
		}
	}

	if len(cfg.Settings.DisplayModes) > 0 {
		switch first := strings.ToLower(strings.TrimSpace(cfg.Settings.DisplayModes[0])); first {
		case "agents", "inbox":
			return first
		}
	}

	return "sesh"
}

func adaptivePickerPopupDimensions(
	width string, height string,
	available gotmux.Size, minimum gotmux.Size, fallback gotmux.Size,
) (string, string) {
	width = strings.TrimSpace(width)
	height = strings.TrimSpace(height)

	if available.Width <= 0 || available.Height <= 0 {
		if popupDimensionIsDynamic(width) {
			width = strconv.Itoa(fallback.Width)
		}

		if popupDimensionIsDynamic(height) {
			height = strconv.Itoa(fallback.Height)
		}

		return width, height
	}

	maximum := gotmux.Size{
		Width:  max(available.Width-popupTerminalMargin, 1),
		Height: max(available.Height-popupTerminalMargin, 1),
	}
	desired := gotmux.Size{
		Width: desiredPickerPopupDimension(
			width,
			available.Width,
			minimum.Width,
			fallback.Width,
			maximum.Width,
		),
		Height: desiredPickerPopupDimension(
			height,
			available.Height,
			minimum.Height,
			fallback.Height,
			maximum.Height,
		),
	}
	balanced := balancePickerPopupSize(desired, maximum, minimum, fallback)

	return strconv.Itoa(balanced.Width), strconv.Itoa(balanced.Height)
}

func popupDimensionIsDynamic(value string) bool {
	return value == "" || strings.EqualFold(value, "auto") || strings.EqualFold(value, "dynamic")
}

func desiredPickerPopupDimension(
	configured string,
	available int,
	minimum int,
	fallback int,
	maximum int,
) int {
	desired := fallback

	if !popupDimensionIsDynamic(configured) {
		parsed, err := strconv.Atoi(strings.TrimSuffix(configured, "%"))
		if err == nil && parsed > 0 {
			desired = parsed
			if strings.HasSuffix(configured, "%") {
				desired = max(max(available*parsed/popupPercentBase, 1), min(fallback, maximum))
			}
		}
	}

	return min(max(desired, min(minimum, maximum)), maximum)
}

func balancePickerPopupSize(
	desired gotmux.Size,
	maximum gotmux.Size,
	minimum gotmux.Size,
	target gotmux.Size,
) gotmux.Size {
	targetRatio := float64(target.Width) / float64(target.Height)
	desiredRatio := float64(desired.Width) / float64(desired.Height)

	if desiredRatio >= targetRatio {
		return desired
	}

	area := float64(desired.Width * desired.Height)
	balancedWidth := math.Sqrt(area * targetRatio)
	balancedHeight := balancedWidth / targetRatio
	scale := min(
		1.0,
		min(float64(maximum.Width)/balancedWidth, float64(maximum.Height)/balancedHeight),
	)
	width := int(math.Round(min(max(balancedWidth*scale, 1), float64(maximum.Width))))
	height := int(math.Round(min(max(balancedHeight*scale, 1), float64(maximum.Height))))
	width = max(width, min(minimum.Width, maximum.Width))
	height = max(height, min(minimum.Height, maximum.Height))

	return gotmux.Size{Width: min(width, maximum.Width), Height: min(height, maximum.Height)}
}

func buildPickerModel(
	ctx context.Context,
	presentation presentation,
	cfg *config.Config,
	state *session.State,
	services tui.Services,
) (*tui.Model, error) {
	switch presentation {
	case presentationPopup:
		model, err := tui.NewPopupModel(ctx, cfg, state, services)

		return model, wrapPickerModelError(err)
	case presentationInline:
		model, err := tui.NewInlineModel(ctx, cfg, state, services)

		return model, wrapPickerModelError(err)
	case presentationFullscreen:
		model, err := tui.NewFullscreenModel(ctx, cfg, state, services)

		return model, wrapPickerModelError(err)
	default:
		return nil, wrapPickerModelError(errUnknownPickerPresentation)
	}
}

func wrapPickerModelError(err error) error {
	if err == nil {
		return nil
	}

	return oops.In("cli").With("operation", "initialize_picker_model").Wrap(err)
}

func runPickerProgram(
	ctx context.Context,
	cmd *cobra.Command,
	model *tui.Model,
	presentation presentation,
) (*tui.Model, error) {
	if presentation == presentationPopup {
		if inFile, outFile, ok := terminalFiles(cmd.InOrStdin(), cmd.OutOrStdout()); ok {
			environ := os.Environ()

			profile, hasProfile := colorProfile(environ)
			if !hasProfile {
				profile = colorprofile.Detect(outFile, environ)
			}

			return runUVPopup(ctx, model, uvRunOptions{
				Input:   inFile,
				Output:  outFile,
				Env:     environ,
				Width:   0,
				Height:  0,
				Profile: profile,
				Resizes: nil,
			})
		}
	}

	output := programOutput(cmd.OutOrStdout())

	programOptions := []tea.ProgramOption{
		tea.WithContext(ctx), tea.WithInput(programInput(cmd.InOrStdin())),
		tea.WithOutput(output), tea.WithoutSignalHandler(),
	}
	if presentation == presentationPopup {
		programOptions = append(programOptions, tea.WithFPS(renderFPS))
	}

	if profile, ok := colorProfile(os.Environ()); ok {
		programOptions = append(programOptions, tea.WithColorProfile(profile))
	}

	if output, ok := cmd.OutOrStdout().(fileDescriptor); ok {
		if width, height, err := term.GetSize(output.Fd()); err == nil {
			model.SetSize(width, height)
			programOptions = append(programOptions, tea.WithWindowSize(width, height))
		}
	}

	if output, ok := cmd.OutOrStdout().(interface{ File() *os.File }); ok {
		model.SetTerminal(output.File())
	}

	program := tea.NewProgram(model, programOptions...)

	final, err := program.Run()
	if typed, ok := final.(*tui.Model); ok {
		return typed, wrapPickerProgramError(err)
	}

	return model, wrapPickerProgramError(err)
}

func programOutput(output io.Writer) io.Writer {
	if _, ok := output.(term.File); ok {
		return output
	}

	terminal, ok := output.(fileDescriptor)
	if !ok || !term.IsTerminal(terminal.Fd()) {
		return output
	}

	return terminalOutput{Writer: output, fd: terminal.Fd()}
}

func colorProfile(environ []string) (colorprofile.Profile, bool) {
	inside := slices.ContainsFunc(environ, func(entry string) bool {
		value, ok := strings.CutPrefix(entry, "TMUX=")

		return ok && value != ""
	})
	if !inside {
		return colorprofile.Unknown, false
	}

	if profile := colorprofile.Env(environ); profile < colorprofile.ANSI {
		return profile, true
	}

	// tmux converts RGB per client, and TrueColor skips bubbletea running `tmux info` before the
	// first frame.
	return colorprofile.TrueColor, true
}

func wrapPickerProgramError(err error) error {
	if err == nil {
		return nil
	}

	return oops.In("cli").With("operation", "execute_picker_program").Wrap(err)
}

func runPickerDeferred(
	ctx context.Context,
	stdin io.Reader,
	stdout io.Writer, stderr io.Writer,
	result tui.Result,
	services *services,
) error {
	if services == nil {
		return nil
	}

	switch result.Action {
	case tui.ExitActionSwitchSession:
		return services.performDeferredSwitch(ctx, result.Target, result.PaneID)
	case tui.ExitActionAttachLocal:
		return services.performDeferredAttach(ctx, result.Target)
	case tui.ExitActionAttachRemote:
		return runRemoteAttach(ctx, stdin, stdout, stderr, result, services)
	case tui.ExitActionDetachOrigin:
		return services.detachInvokingClient(ctx)
	case tui.ExitActionNone, tui.ExitActionReplayKey, tui.ExitActionOpenTaskProject:
	}

	return nil
}

func runRemoteAttach(
	ctx context.Context,
	stdin io.Reader,
	stdout io.Writer, stderr io.Writer,
	result tui.Result,
	services *services,
) error {
	if services.remote.Remote == nil {
		return oops.In("cli").
			With("operation", "prepare_remote_attach").
			Wrap(errRemoteAttachUnavailable)
	}

	command, err := services.remote.Remote.Attach(
		services.withInvokingClient(ctx),
		result.Target,
		result.PaneID,
	)
	if err != nil {
		return oops.In("cli").With("operation", "prepare_remote_attach").Wrap(err)
	}

	if command == nil {
		return oops.In("cli").
			With("operation", "prepare_remote_attach").
			Wrap(errRemoteAttachCommandUnavailable)
	}

	command.SetStdin(stdin)
	command.SetStdout(stdout)
	command.SetStderr(stderr)

	if err := command.Run(); err != nil {
		return oops.In("cli").With("operation", "run_remote_attach").Wrap(err)
	}

	return nil
}

func invokingClientFromContext(ctx context.Context) (string, gotmux.TmuxVars, bool) {
	if ctx == nil {
		return "", gotmux.TmuxVars{TMUX: "", TMUXPane: ""}, false
	}

	val, ok := ctx.Value(invokingClientContextKey{}).(invokingClient)
	if !ok {
		return "", gotmux.TmuxVars{TMUX: "", TMUXPane: ""}, false
	}

	return val.clientName, val.tmuxVars, true
}

func invokingPickerClient(ctx context.Context, server *gotmux.Server) (gotmux.ClientInfo, error) {
	if clientName, tmuxVars, ok := invokingClientFromContext(ctx); ok {
		return invokingPickerClientWith(ctx, server, clientName, tmuxVars)
	}

	return invokingPickerClientWith(
		ctx,
		server,
		os.Getenv(clientEnvironment),
		gotmux.TmuxVars{TMUX: os.Getenv("TMUX"), TMUXPane: os.Getenv("TMUX_PANE")},
	)
}

func invokingPickerClientWith(
	ctx context.Context,
	server *gotmux.Server,
	clientName string,
	tmuxVars gotmux.TmuxVars,
) (gotmux.ClientInfo, error) {
	if clientName != "" && tmuxVars.TMUX == "" && tmuxVars.TMUXPane == "" {
		return popupClient(ctx, server, clientName)
	}

	current, err := server.CurrentFrom(ctx, tmuxVars)
	if err != nil {
		return gotmux.ClientInfo{}, remoteCLIError("resolve_invoking_picker_session", err)
	}

	currentSession, present := current.Session.Get()
	if !present {
		return gotmux.ClientInfo{}, session.ErrInvokingClientUnavailable
	}

	clients, err := currentSession.Handle().Clients(ctx)
	if err != nil {
		return gotmux.ClientInfo{}, remoteCLIError("resolve_invoking_picker_clients", err)
	}

	return selectEligiblePickerClient(clients, clientName)
}

func selectEligiblePickerClient(
	clients []gotmux.ClientInfo,
	clientName string,
) (gotmux.ClientInfo, error) {
	var eligible []gotmux.ClientInfo

	for _, client := range clients {
		if !client.Control {
			eligible = append(eligible, client)
		}
	}

	if clientName != "" {
		for _, client := range eligible {
			if string(client.Name) == clientName {
				return client, nil
			}
		}

		return gotmux.ClientInfo{}, session.ErrInvokingClientUnavailable
	}

	if len(eligible) != 1 {
		return gotmux.ClientInfo{}, session.ErrInvokingClientUnavailable
	}

	return eligible[0], nil
}

func sessionNameLoads(
	summaries []session.AgentSummary,
	cache map[string]sessionNameState,
) []sessionNameLoad {
	loads := make([]sessionNameLoad, 0)
	byPath := make(map[string]int)

	for _, summary := range summaries {
		for index := range summary.Agents {
			agent := &summary.Agents[index]
			if agent.Harness != string(aht.HarnessPi) ||
				strings.TrimSpace(agent.SessionPath) == "" {
				continue
			}

			position, found := byPath[agent.SessionPath]
			if !found {
				if len(loads) == nameCacheLimit {
					continue
				}

				position = len(loads)
				byPath[agent.SessionPath] = position
				loads = append(loads, sessionNameLoad{
					path: agent.SessionPath, state: cache[agent.SessionPath], agents: nil,
				})
			}

			loads[position].agents = append(loads[position].agents, agent)
		}
	}

	return loads
}

func readPickerSessionNames(ctx context.Context, loads []sessionNameLoad) {
	limit := min(nameFileReadLimit, nameRefreshReadLimit/len(loads))

	var readers errgroup.Group
	readers.SetLimit(nameReaders)

	for index := range loads {
		if ctx.Err() != nil {
			break
		}

		readers.Go(func() error {
			loads[index].state = readPickerSessionName(
				ctx,
				loads[index].path,
				loads[index].state,
				int64(limit),
			)

			return nil
		})
	}

	_ = readers.Wait()
}

func readPickerSessionName(
	ctx context.Context,
	path string,
	state sessionNameState,
	limit int64,
) sessionNameState {
	if ctx.Err() != nil {
		return state
	}

	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return state
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return state
	}

	if sessionNameReset(state, info) {
		state = sessionNameState{
			offset:   0,
			name:     "",
			hasInfo:  false,
			skipping: false,
			stamp:    sessionNameStamp{Inode: 0, Size: 0, Modified: 0},
			stamped:  false,
		}
	}

	state.stamp = newSessionNameStamp(info)
	state.stamped = true
	remaining := info.Size() - state.offset
	length := min(remaining, limit)
	reader := io.NewSectionReader(file, state.offset, length)

	return decodePickerSessionName(ctx, reader, state, length == remaining)
}

func sessionNameReset(state sessionNameState, info os.FileInfo) bool {
	if !state.stamped {
		return false
	}

	current := newSessionNameStamp(info)

	return current.Inode != state.stamp.Inode || current.Size < state.stamp.Size ||
		(current.Size == state.stamp.Size && current.Modified != state.stamp.Modified)
}

func decodePickerSessionName(
	ctx context.Context,
	input io.Reader,
	state sessionNameState,
	atFileEnd bool,
) sessionNameState {
	reader := bufio.NewReaderSize(input, nameLineLimit)

	for ctx.Err() == nil {
		line, err := reader.ReadSlice('\n')
		if len(line) == 0 || ctx.Err() != nil {
			break
		}

		if errors.Is(err, bufio.ErrBufferFull) {
			state.skipping = true
			state.offset += int64(len(line))

			continue
		}

		if err != nil && !errors.Is(err, io.EOF) {
			break
		}

		if !state.skipping && !sessionNameLineComplete(line, atFileEnd) {
			break
		}

		if !state.skipping {
			state = sessionNameEntry(line, state)
		}

		state.offset += int64(len(line))
		state.skipping = line[len(line)-1] != '\n' && state.skipping
	}

	return state
}

func sessionNameLineComplete(line []byte, atFileEnd bool) bool {
	return line[len(line)-1] == '\n' || (atFileEnd && json.Valid(line))
}

func sessionNameEntry(line []byte, state sessionNameState) sessionNameState {
	if !bytes.Contains(line, []byte(`"session_info"`)) {
		return state
	}

	var entry sessionInfo
	if json.Unmarshal(line, &entry) != nil || entry.Type != "session_info" {
		return state
	}

	state.hasInfo = true

	state.name = ""
	if entry.Name != nil {
		state.name = strings.TrimSpace(*entry.Name)
	}

	return state
}

func harnessSessionLabel(agent session.AgentSession) string {
	if label := strings.TrimSpace(agent.HarnessSession); label != "" {
		return label
	}

	if label := harnessSessionPathLabel(agent); label != "" {
		return label
	}

	if id := strings.TrimSpace(agent.RegistryID); id != "" {
		return id
	}

	return "unknown"
}

func harnessSessionPathLabel(agent session.AgentSession) string {
	path := strings.TrimSpace(agent.SessionPath)
	if path == "" {
		return ""
	}

	label := filepath.Base(path)
	if label == "." || label == string(filepath.Separator) {
		return ""
	}

	if agent.Harness == string(aht.HarnessPi) {
		if id := piSessionID(label); id != "" {
			return id
		}
	}

	return label
}

func piSessionID(filename string) string {
	const uuidFormat = "00000000-0000-0000-0000-000000000000"

	stem := strings.TrimSuffix(filename, filepath.Ext(filename))

	_, id, ok := strings.CutLast(stem, "_")
	if !ok {
		return ""
	}

	if len(id) != len(uuidFormat) {
		return ""
	}

	for index, char := range id {
		switch uuidFormat[index] {
		case '-':
			if char != '-' {
				return ""
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", char) {
				return ""
			}
		}
	}

	return id
}

func (r *transcriptNameCache) annotateInventory(
	ctx context.Context,
	summaries []session.AgentSummary,
) {
	r.mu.Lock()
	defer r.mu.Unlock()

	storePath := sessionNamesPath()

	if !r.restored {
		r.restored = true
		r.cache = loadSessionNames(storePath)
	}

	loads := sessionNameLoads(summaries, r.cache)
	if len(loads) != 0 {
		readPickerSessionNames(ctx, loads)
	}

	previous := r.cache

	r.cache = make(map[string]sessionNameState, len(loads))
	for _, load := range loads {
		r.cache[load.path] = load.state
		if !load.state.hasInfo {
			continue
		}

		for _, agent := range load.agents {
			agent.HarnessSession = load.state.name
			agent.HarnessSession = harnessSessionLabel(*agent)
		}
	}

	if maps.Equal(previous, r.cache) {
		return
	}

	err := saveSessionNames(storePath, r.cache)
	if !r.saveEpisode.Observe(err) {
		return
	}

	if err != nil {
		zerolog.Ctx(ctx).Warn().Str("component", "picker").
			Str("operation", "save_session_names").Str("status", "degraded").
			Str("reason", "save_failed").
			Func(logging.Cause(err)).Msg("session names were not stored")

		return
	}

	zerolog.Ctx(ctx).Info().Str("component", "picker").
		Str("operation", "save_session_names").Str("status", "recovered").
		Msg("session names are stored again")
}
