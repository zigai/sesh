//go:build linux || darwin

package picker

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/samber/oops"
	"github.com/spf13/cobra"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/cli/actioncli"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/pickeripc"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/setup"
	"github.com/zigai/sesh/internal/tui"
)

type popupRequest struct {
	socket string
	client string
	pane   string
	mode   string
}

type popupHandoff struct {
	request popupRequest
	replay  string
	project string
}

func finishPopupPicker(
	ctx context.Context,
	cmd *cobra.Command,
	finalModel *tui.Model,
	services *services,
	workspace app.Workspace,
	state *session.State,
	startMode string,
	completed bool,
) (popupHandoff, error) {
	request := popupRequest{
		socket: workspace.Socket,
		client: os.Getenv(clientEnvironment),
		pane:   services.currentPane,
		mode:   popupModeFlag(cmd),
	}
	handoff := popupHandoff{request: request, replay: "", project: ""}

	_, _, remoteAttach := finalModel.DeferredRemoteAttach()
	remoteAttach = completed && remoteAttach

	var deferredErr error
	if remoteAttach {
		// The remote session runs in the popup's terminal.
		deferredErr = runPickerDeferred(
			ctx,
			cmd.InOrStdin(),
			cmd.OutOrStdout(),
			cmd.ErrOrStderr(),
			finalModel,
			services,
		)
	}

	// Closing the popup signals this process, which outlives it to finish the work.
	signal.Ignore(syscall.SIGHUP, syscall.SIGTERM)

	target, selected := finalModel.DeferredSwitchTarget()
	if completed && selected && !validPopupTarget(target) {
		closeErr := closePopupByName(ctx, services.server, request.client)

		return handoff, errors.Join(
			deferredErr,
			closeErr,
			oops.In("cli").With("operation", "switch_picker_session").Wrap(errPickerHandoffInvalid),
		)
	}

	heights := changedPopupHeights(state, finalModel.FittingPopupHeights())
	needsRefresh := len(heights) > 0 || state.PopupDisplayMode != startMode

	var (
		client     gotmux.ClientInfo
		haveClient bool
		closeErr   error
		enterErr   error
	)

	switch {
	case !completed:
		closeErr = closePopupByName(ctx, services.server, request.client)

		return handoff, errors.Join(deferredErr, closeErr)

	case selected && !remoteAttach:
		views := services.takeDeferredAgentViews()
		client, haveClient, closeErr, enterErr = services.performPopupSwitch(
			ctx,
			target,
			finalModel.DeferredSwitchPane(),
			request.client,
			services.currentSessionID,
			views,
			heights,
		)

	default:
		closeErr, deferredErr, enterErr = finishPopupNonSwitch(
			ctx, cmd, finalModel, services, request, &handoff, remoteAttach, deferredErr, heights,
		)
	}

	refreshErr := refreshPopupIfNeeded(
		ctx, cmd, services.server, workspace, request, client, haveClient, needsRefresh,
	)

	return handoff, errors.Join(deferredErr, closeErr, enterErr, refreshErr)
}

func finishPopupNonSwitch(
	ctx context.Context,
	cmd *cobra.Command,
	finalModel *tui.Model,
	services *services,
	request popupRequest,
	handoff *popupHandoff,
	remoteAttach bool,
	deferredErr error,
	heights []session.PopupHeight,
) (error, error, error) {
	closeErr := closePopupByName(ctx, services.server, request.client)

	if !remoteAttach {
		deferredErr = runPickerDeferred(
			ctx,
			cmd.InOrStdin(),
			cmd.OutOrStdout(),
			cmd.ErrOrStderr(),
			finalModel,
			services,
		)
	}

	handoff.replay = finalModel.ReplayKey()
	handoff.project = finalModel.TaskProject()

	// Replay a floating-terminal key immediately after the popup closes so it does not wait on
	// history fsyncs or background worker shutdown.
	if handoff.replay != "" {
		deferredErr = errors.Join(
			deferredErr,
			replayPickerKey(ctx, services.server, handoff.replay, request.client),
		)
		handoff.replay = ""
	}

	views := services.takeDeferredAgentViews()
	enterErr := services.recordPickerState(ctx, "", views, heights)

	return closeErr, deferredErr, enterErr
}

func refreshPopupIfNeeded(
	ctx context.Context,
	cmd *cobra.Command,
	server *gotmux.Server,
	workspace app.Workspace,
	request popupRequest,
	client gotmux.ClientInfo,
	haveClient bool,
	needsRefresh bool,
) error {
	if !needsRefresh {
		return nil
	}

	if !haveClient {
		var err error

		client, err = popupClient(ctx, server, request.client)
		if err != nil {
			return err
		}
	}

	return refreshPopupCommand(ctx, cmd, server, workspace, request.mode, client)
}

func closePopupByName(ctx context.Context, server *gotmux.Server, name string) error {
	if name == "" {
		return session.ErrInvokingClientUnavailable
	}

	client, err := server.ClientHandle(gotmux.ClientName(name))
	if err != nil {
		return session.ErrInvokingClientUnavailable
	}

	return remoteCLIError("close_picker_popup", client.ClosePopup(ctx))
}

func validPopupTarget(target session.Session) bool {
	return target.ID != "" && target.Name != "" && target.Kind == session.KindLive &&
		target.Origin == session.OriginLocal
}

func (handoff popupHandoff) open(
	ctx context.Context,
	cmd *cobra.Command,
	server *gotmux.Server,
	cfg *config.Config,
	remoteFactory RemoteFactory,
) error {
	return errors.Join(
		replayPickerKey(ctx, server, handoff.replay, handoff.request.client),
		openHandoffTaskMenu(ctx, cmd, cfg, handoff.project, handoff.request, remoteFactory),
	)
}

func popupModeFlag(cmd *cobra.Command) string {
	mode, _ := cmd.Flags().GetString(modeFlag)

	return mode
}

func popupClient(
	ctx context.Context,
	server *gotmux.Server,
	name string,
) (gotmux.ClientInfo, error) {
	clients, err := server.Clients(ctx)
	if err != nil {
		return gotmux.ClientInfo{}, remoteCLIError("list_picker_clients", err)
	}

	index := slices.IndexFunc(
		clients,
		func(client gotmux.ClientInfo) bool { return string(client.Name) == name },
	)
	if index < 0 {
		return gotmux.ClientInfo{}, session.ErrInvokingClientUnavailable
	}

	return clients[index], nil
}

func changedPopupHeights(
	state *session.State,
	heights []session.PopupHeight,
) []session.PopupHeight {
	var changed []session.PopupHeight

	for _, fit := range heights {
		if state.PopupHeight(fit.Mode) != fit.Height {
			changed = append(changed, fit)
		}
	}

	return changed
}

func refreshPopupCommand(
	ctx context.Context,
	cmd *cobra.Command,
	server *gotmux.Server,
	workspace app.Workspace,
	mode string,
	client gotmux.ClientInfo,
) error {
	state, err := session.LoadState(workspace.History)
	if err != nil {
		return oops.In("cli").With("operation", "load_history").Wrap(err)
	}

	executable, err := os.Executable()
	if err != nil {
		return oops.In("cli").With("operation", "resolve_executable").Wrap(err)
	}

	return savePopupCommand(ctx, cmd, server, workspace, state, mode, executable, client)
}

func openHandoffTaskMenu(
	ctx context.Context,
	cmd *cobra.Command,
	cfg *config.Config,
	project string,
	request popupRequest,
	remoteFactory RemoteFactory,
) error {
	if project == "" {
		return nil
	}

	runtime, err := actioncli.OpenRuntime(cmd, cfg)
	if err != nil {
		return err
	}

	return errors.Join(
		openTaskPicker(
			ctx,
			cmd,
			cfg,
			runtime,
			action.Caller{
				Client:  request.client,
				Pane:    request.pane,
				Session: "",
				Width:   "",
				Height:  "",
			},
			remoteFactory,
			project,
		),
		runtime.Close(),
	)
}

func savePopupCommand(
	ctx context.Context,
	cmd *cobra.Command,
	server *gotmux.Server,
	workspace app.Workspace,
	state *session.State,
	mode string,
	executable string,
	client gotmux.ClientInfo,
) error {
	width, height := popupDimensions(
		workspace.Config,
		state,
		gotmux.Size{Width: client.Width, Height: client.Height},
	)
	// The formats in the command expand when the key is pressed, so it fits any pane and session.
	command := popupCommand(cmd, workspace, mode, executable, width, height)
	size := strconv.Itoa(client.Width) + "x" + strconv.Itoa(client.Height)

	if err := server.Batch().
		SetServerUserOption(setup.PopupCommandOption(mode), command).
		SetServerUserOption(setup.PopupSizeOption(mode), size).
		Run(ctx); err != nil {
		return remoteCLIError("save_popup_command", err)
	}

	return nil
}

func popupCommand(
	cmd *cobra.Command,
	workspace app.Workspace,
	mode string,
	executable string,
	width string,
	height string,
) string {
	display := []string{
		"display-popup",
		"-B",
		"-E",
		"-x",
		"C",
		"-y",
		"C",
		"-w",
		width,
		"-h",
		height,
	}

	style := popupOptions(gotmux.Program{}, width, height, workspace.Config.Theme.Background).Style
	if style != "" {
		display = append(display, "-s", style)
	}

	display = append(display, "-e", clientEnvironment+"=#{client_name}", "--")
	args := popupArguments(cmd, "#{socket_path}", "#{session_id}", "#{pane_id}", mode, time.Time{})
	display = append(display, popupProgramArgs(executable, workspace.Socket, mode, args)...)

	quoted := make([]string, 0, len(display))
	for _, word := range display {
		quoted = append(quoted, tmuxWord(word))
	}

	return strings.Join(quoted, " ")
}

func popupProgramArgs(
	executable string,
	tmuxSocket string,
	mode string,
	args []string,
) []string {
	if mode != modeSnapshots && mode != modeKeys {
		if shim, ok := pickeripc.ShimExecutable(executable); ok {
			if ipcSocket := pickeripc.SocketPath("", tmuxSocket); ipcSocket != "" {
				return slices.Concat(
					[]string{shim, "--ipc-socket", ipcSocket, "--fallback", executable, "--"},
					args,
				)
			}
		}
	}

	return append([]string{executable}, args...)
}

func tmuxWord(word string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`).Replace(word) + `"`
}
