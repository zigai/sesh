//go:build linux || darwin

package picker

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"
	"github.com/samber/oops"
	"github.com/spf13/cobra"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/setup"
	"github.com/zigai/sesh/internal/tui/whichkey"
)

const (
	keysUIVerb   = "keys-ui"
	keysTableFlg = "table"
	modeKeys     = "keys"
	keysPopupPct = "75%"
	keysMinWidth = 50
	keysMinHgt   = 14
)

func newPickKeysUICommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:    keysUIVerb,
		Short:  "Run the tmux key bindings browser inside its popup",
		Hidden: true,
		Args:   clibase.UsageArgs(cobra.NoArgs),
		Annotations: map[string]string{
			clibase.AnnotationBackgroundLog: annotationEnabled,
			clibase.AnnotationLiveIO:        annotationEnabled,
			clibase.AnnotationOperation:     "keys_picker",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPickKeysUI(clibase.CommandContext(cmd), cmd)
		},
	}

	clibase.AddSocketFlag(cmd)
	cmd.Flags().String(keysTableFlg, "", "Key table to show initially")
	cmd.Flags().Bool(popupChildFlag, false, "Run as the program of a picker popup")
	cmd.Flags().String(targetPaneFlag, "", "Invoking tmux pane")

	return cmd
}

func runPickKeysUI(ctx context.Context, cmd *cobra.Command) error {
	if !hasTerminal(cmd) {
		return clibase.NewExitError(clibase.ExitCodeUsage, errPickerTerminalRequired)
	}

	cfg, err := clibase.LoadCommandConfig(ctx, cmd)
	if err != nil {
		return err
	}

	workspace, err := app.Resolve(cfg, clibase.CommandLocations(cmd))
	if err != nil {
		return err
	}

	server, err := workspace.OpenTmux()
	if err != nil {
		return oops.In("cli").With("operation", "open_tmux").Wrap(err)
	}

	table, _ := cmd.Flags().GetString(keysTableFlg)
	popupChild, _ := cmd.Flags().GetBool(popupChildFlag)

	workerCtx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()

	model := whichkey.NewModel(workerCtx, cfg, whichkey.NewTmuxSource(server), table)

	runErr := runKeysProgram(ctx, cmd, model)

	stopWorkers()
	model.Close()

	if runErr != nil {
		return oops.In("cli").With("operation", "execute_keys_picker").Wrap(runErr)
	}

	selected, hasSelected := model.SelectedBinding()

	return finishKeysPicker(ctx, server, popupChild, selected, hasSelected)
}

func runKeysProgram(ctx context.Context, cmd *cobra.Command, model *whichkey.Model) error {
	options := []tea.ProgramOption{
		tea.WithContext(ctx),
		tea.WithInput(programInput(cmd.InOrStdin())),
		tea.WithOutput(ProgramOutput(cmd.OutOrStdout())),
		tea.WithoutSignalHandler(),
		tea.WithFPS(renderFPS),
	}

	if profile, ok := colorProfile(os.Environ()); ok {
		options = append(options, tea.WithColorProfile(profile))
	}

	if output, ok := cmd.OutOrStdout().(fileDescriptor); ok {
		if width, height, sizeErr := term.GetSize(output.Fd()); sizeErr == nil {
			model.SetSize(width, height)
			options = append(options, tea.WithWindowSize(width, height))
		}
	}

	_, err := tea.NewProgram(model, options...).Run()

	return err
}

func finishKeysPicker(
	ctx context.Context,
	server *gotmux.Server,
	popupChild bool,
	selected whichkey.Binding,
	hasSelected bool,
) error {
	if popupChild {
		// Closing the popup signals this process, which outlives it to run the selected binding.
		signal.Ignore(syscall.SIGHUP, syscall.SIGTERM)

		clientName := os.Getenv(clientEnvironment)
		if clientName == "" {
			return session.ErrInvokingClientUnavailable
		}

		client, err := server.ClientHandle(gotmux.ClientName(clientName))
		if err != nil {
			return session.ErrInvokingClientUnavailable
		}

		batch := server.Batch().ClosePopup(client)
		if hasSelected {
			queueSelectedBinding(batch, client, selected)
		}

		if err := batch.Run(ctx); err != nil {
			return remoteCLIError("close_keys_popup", err)
		}

		return nil
	}

	if !hasSelected {
		return nil
	}

	client, err := invokingPickerClient(ctx, server)
	if err != nil {
		return err
	}

	return executeSelectedBinding(ctx, server, client.Handle(), selected)
}

func queueSelectedBinding(batch *gotmux.Batch, client gotmux.Client, binding whichkey.Binding) {
	if binding.Table != "" && binding.Table != "root" {
		batch.SwitchClientKeyTable(client, gotmux.KeyTable(binding.Table))
	}

	batch.SendClientKey(client, gotmux.Key(binding.Key))
}

func executeSelectedBinding(
	ctx context.Context,
	server *gotmux.Server,
	client gotmux.Client,
	binding whichkey.Binding,
) error {
	batch := server.Batch()
	queueSelectedBinding(batch, client, binding)

	if err := batch.Run(ctx); err != nil {
		return oops.In("cli").
			With("operation", "run_key_binding", "table", binding.Table, "key", binding.Key).
			Wrap(err)
	}

	return nil
}

func keysPopupArguments(
	cmd *cobra.Command,
	socketPath string,
	paneID string,
) []string {
	arguments := []string{
		"pick", keysUIVerb, "--socket", socketPath, "--" + setup.BindingFlag, "--" + popupChildFlag,
	}

	if paneID != "" {
		arguments = append(arguments, "--"+targetPaneFlag, paneID)
	}

	return append(arguments, forwardedKeysConfigFlags(cmd)...)
}

func forwardedKeysConfigFlags(cmd *cobra.Command) []string {
	var arguments []string

	if cmd.Flags().Lookup("config") != nil {
		if value, _ := cmd.Flags().GetString("config"); value != "" {
			arguments = append(arguments, "--config", value)
		}
	}

	if noConfig, _ := cmd.Flags().GetBool("no-config"); noConfig {
		arguments = append(arguments, "--no-config")
	}

	return arguments
}
