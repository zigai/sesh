//go:build linux || darwin

package task

import (
	"errors"
	"os"
	"strings"
	"syscall"

	"github.com/charmbracelet/x/term"
	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/spf13/cobra"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/cli/actioncli"
	"github.com/zigai/sesh/internal/cli/clibase"
	cmdpicker "github.com/zigai/sesh/internal/cli/cmd/picker"
	"github.com/zigai/sesh/internal/task"
)

const (
	popupExecVerb    = "popup-exec"
	popupHandoffVerb = "popup-handoff"
)

func NewCommand(remoteFactory cmdpicker.RemoteFactory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "task",
		Short: "Start tasks in their own windows and worktrees",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}

			return clibase.UnknownCommandError(cmd, args[0])
		},
		RunE: clibase.RequireSubcommand,
	}

	cmd.AddCommand(
		cmdpicker.NewTaskMenuCommand(remoteFactory),
		cmdpicker.NewTaskPickerUICommand(remoteFactory),
		actioncli.Command(action.TaskNew, actioncli.Options[action.NewTask, action.StartedTask]{
			Operation:    "",
			SuccessOwned: false,
			Configure:    nil,
			Prepare:      nil,
			Frontend:     nil,
			Render:       nil,
		}),
		actioncli.Command(action.TaskOffer, actioncli.Options[action.OfferTask, action.TaskOffered]{
			Operation:    "",
			SuccessOwned: false,
			Configure:    nil,
			Prepare:      nil,
			Frontend:     nil,
			Render:       nil,
		}),
		actioncli.Command(action.TaskTab, actioncli.Options[action.OpenTab, action.OpenedTab]{
			Operation:    "",
			SuccessOwned: false,
			Configure:    nil,
			Prepare:      nil,
			Frontend:     nil,
			Render:       nil,
		}),
		actioncli.Command(
			action.TaskPopup,
			actioncli.Options[action.OpenTaskPopup, action.ToggledTaskPopup]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(
			action.TaskRelayout,
			actioncli.Options[action.RelayoutTask, action.RelaidOutTask]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(action.TaskSleep, actioncli.Options[action.SleepTask, action.SleptTask]{
			Operation:    "",
			SuccessOwned: false,
			Configure:    nil,
			Prepare:      nil,
			Frontend:     nil,
			Render:       nil,
		}),
		actioncli.Command(action.TaskWake, actioncli.Options[action.WakeTask, action.WokenTask]{
			Operation:    "",
			SuccessOwned: false,
			Configure:    nil,
			Prepare:      nil,
			Frontend:     nil,
			Render:       nil,
		}),
		actioncli.Command(action.TaskOpen, actioncli.Options[action.OpenTask, action.OpenedTask]{
			Operation:    "",
			SuccessOwned: false,
			Configure:    nil,
			Prepare:      nil,
			Frontend:     nil,
			Render:       nil,
		}),
		actioncli.Command(
			action.TaskFinish,
			actioncli.Options[action.FinishTask, action.FinishedTask]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(
			action.TaskRun,
			actioncli.Options[action.RunTaskAction, action.StartedTaskAction]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		actioncli.Command(
			action.TaskMerge,
			actioncli.Options[action.MergeTask, action.StartedTaskMerge]{
				Operation:    "",
				SuccessOwned: false,
				Configure:    nil,
				Prepare:      nil,
				Frontend:     nil,
				Render:       nil,
			},
		),
		newPopupExecCommand(),
		newPopupHandoffCommand(),
		newPlaceholderCommand(),
		newActionRunCommand(),
		newMergeRunCommand(),
	)

	return cmd
}

func newPopupExecCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:    popupExecVerb,
		Short:  "Ensure and attach to the popup terminal for the invoking pane",
		Hidden: true,
		Args:   clibase.UsageArgs(cobra.NoArgs),
		RunE:   runPopupExec,
		Annotations: map[string]string{
			clibase.AnnotationOperation: "task_popup",
			clibase.AnnotationLiveIO:    "true",
		},
	}

	actioncli.AddEnvironmentFlags(cmd)

	return cmd
}

func runPopupExec(cmd *cobra.Command, _ []string) error {
	ctx := clibase.CommandContext(cmd)

	cfg, err := clibase.LoadCommandConfig(cmd.Context(), cmd)
	if err != nil {
		return err
	}

	runtime, err := actioncli.OpenRuntime(cmd, cfg)
	if err != nil {
		return err
	}

	outerDir := os.Getenv(task.PopupOuterDirEnv)
	if outerDir == "" {
		outerDir, _ = os.Getwd()
	}

	width, height := popupTerminalSize()

	plan, err := runtime.Local.PrepareTaskPopupExec(ctx, app.TaskPopupExecRequest{
		OuterSocket:  os.Getenv(task.PopupOuterSocketEnv),
		OuterClient:  os.Getenv(task.PopupOuterClientEnv),
		OuterSession: os.Getenv(task.PopupOuterSessionEnv),
		OuterWindow:  os.Getenv(task.PopupOuterWindowEnv),
		OuterDir:     outerDir,
		OuterTerm:    os.Getenv(task.PopupOuterTermEnv),
		OuterTask:    os.Getenv(task.PopupOuterTaskEnv),
		PopupTTY:     app.PopupClientTTY(ctx, os.Stdin),
		TmuxEnv:      os.Getenv("TMUX"),
		ClientEnv:    os.Environ(),
		Width:        width,
		Height:       height,
	})

	closeErr := runtime.Close()
	if err != nil {
		return errors.Join(err, closeErr)
	}

	env := applyPopupExecEnv(os.Environ(), plan.Env)

	zerolog.Ctx(ctx).Info().
		Str("component", "cli").
		Str("operation", "task_popup").
		Str("status", "ok").
		Str("session", plan.SessionName).
		Msg("handing off to the task popup terminal")

	if execErr := syscall.Exec(plan.Argv[0], plan.Argv, env); execErr != nil {
		return errors.Join(
			oops.In("cli").With("operation", "attach_task_popup").Wrap(execErr),
			closeErr,
		)
	}

	return closeErr
}

func popupTerminalSize() (int, int) {
	if width, height, err := term.GetSize(os.Stdout.Fd()); err == nil && width > 0 && height > 0 {
		return width, height
	}

	if width, height, err := term.GetSize(os.Stdin.Fd()); err == nil && width > 0 && height > 0 {
		return width, height
	}

	return 0, 0
}

func applyPopupExecEnv(base []string, updates []string) []string {
	drop := make(map[string]struct{}, len(updates))
	sets := make([]string, 0, len(updates))

	for _, entry := range updates {
		if name, _, hasEq := strings.Cut(entry, "="); hasEq {
			drop[name] = struct{}{}

			sets = append(sets, entry)
		} else if entry != "" {
			drop[entry] = struct{}{}
		}
	}

	merged := make([]string, 0, len(base)+len(sets))
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		if _, remove := drop[name]; remove {
			continue
		}

		merged = append(merged, entry)
	}

	return append(merged, sets...)
}

func newPopupHandoffCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:    popupHandoffVerb,
		Short:  "Close the popup terminal and forward a key to the outer tmux client",
		Hidden: true,
		Args:   clibase.UsageArgs(cobra.NoArgs),
		RunE:   runPopupHandoff,
		Annotations: map[string]string{
			clibase.AnnotationOperation: "task_popup_handoff",
		},
	}

	actioncli.AddEnvironmentFlags(cmd)
	cmd.Flags().String("popup-socket", "", "Popup tmux server socket name")
	cmd.Flags().String("popup-client", "", "Invoking popup tmux client name")
	cmd.Flags().String("key", "", "Key to forward to the outer tmux client")
	cmd.Flags().Bool("reopen", false, "Reopen the popup terminal after forwarding the key")

	return cmd
}

func runPopupHandoff(cmd *cobra.Command, _ []string) error {
	ctx := clibase.CommandContext(cmd)

	cfg, err := clibase.LoadCommandConfig(ctx, cmd)
	if err != nil {
		return err
	}

	runtime, err := actioncli.OpenRuntime(cmd, cfg)
	if err != nil {
		return err
	}

	popupSocket, _ := cmd.Flags().GetString("popup-socket")
	popupClient, _ := cmd.Flags().GetString("popup-client")
	key, _ := cmd.Flags().GetString("key")
	reopen, _ := cmd.Flags().GetBool("reopen")

	return errors.Join(
		runtime.Local.HandoffPopup(ctx, popupSocket, popupClient, key, reopen),
		runtime.Close(),
	)
}
