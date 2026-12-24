//go:build linux || darwin

package picker

import (
	"context"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/samber/oops"
	"github.com/spf13/cobra"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/cli/actioncli"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/task"
)

type popupFrontend struct {
	cmd    *cobra.Command
	remote RemoteFactory
}

func newPickPopupCommand(remoteFactory RemoteFactory) *cobra.Command {
	return actioncli.Command(
		action.PickPopup,
		actioncli.Options[action.OpenPicker, action.ClosedPicker]{
			Operation:    "picker",
			SuccessOwned: false,
			Configure: func(cmd *cobra.Command) {
				cmd.Annotations[clibase.AnnotationLiveIO] = annotationEnabled
				cmd.Annotations[clibase.AnnotationBackgroundLog] = annotationEnabled
			},
			Prepare: nil,
			Frontend: func(cmd *cobra.Command) action.Dispatcher {
				return popupFrontend{cmd: cmd, remote: remoteFactory}
			},
			Render: nil,
		},
	)
}

func (frontend popupFrontend) Accepts(at action.Location, id action.ID) bool {
	return at.Kind == action.LocationLocal && id == action.PickPopup.ID
}

func (frontend popupFrontend) Dispatch(
	ctx context.Context,
	invocation action.Invocation,
) (any, error) {
	launchedAt := time.Now()

	workspace, err := clibase.ResolveWorkspace(ctx, frontend.cmd)
	if err != nil {
		return nil, err
	}

	open, _ := invocation.Input.(action.OpenPicker)

	if err := openPickerPopup(
		ctx,
		frontend.cmd,
		workspace,
		invocation.Caller,
		open.Mode,
		launchedAt,
	); err != nil {
		return nil, err
	}

	return action.ClosedPicker{}, nil
}

func checkPopupClientSession(
	ctx context.Context,
	server *gotmux.Server,
	client gotmux.ClientInfo,
	expected string, shown string,
) error {
	if expected == "" || expected == shown {
		return nil
	}

	if strings.HasPrefix(expected, "$") {
		return session.ErrInvokingClientUnavailable
	}

	if name, ok := client.Raw("session_name"); ok {
		if string(name) == expected {
			return nil
		}

		return session.ErrInvokingClientUnavailable
	}

	rows, err := session.ListLive(ctx, server, "")
	if err != nil {
		return oops.In("cli").With("operation", "resolve_popup_session").Wrap(err)
	}

	if !slices.ContainsFunc(
		rows,
		func(row session.Session) bool { return row.ID == shown && row.Name == expected },
	) {
		return session.ErrInvokingClientUnavailable
	}

	return nil
}

func resolvePickerTargetPane(
	ctx context.Context,
	server *gotmux.Server,
	client gotmux.ClientInfo,
	callerPane string,
) string {
	targetPane := callerPane
	if targetPane == "" {
		targetPane = os.Getenv("TMUX_PANE")
	}

	if restoredPane := closeBorrowedTaskPopup(ctx, server, client); restoredPane != "" {
		return restoredPane
	}

	return targetPane
}

func closeBorrowedTaskPopup(
	ctx context.Context,
	server *gotmux.Server,
	client gotmux.ClientInfo,
) string {
	cond := gotmux.Format(
		"#{&&:#{" + task.OptionPopupPane + "},#{==:#{window_modal_pane},#{" + task.OptionPopupPane + "}}}",
	)

	raw, err := client.Handle().Format(ctx, cond)
	if err != nil || strings.TrimSpace(string(raw)) != "1" {
		return ""
	}

	if err := task.NewParkedPopups(server).CloseModal(ctx, client.Handle()); err != nil {
		return ""
	}

	paneRaw, err := client.Handle().Format(ctx, "#{pane_id}")
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(paneRaw))
}
