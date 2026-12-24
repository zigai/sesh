package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"sync"
	"syscall"

	"github.com/samber/oops"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/cli/clibase"

	cmdagent "github.com/zigai/sesh/internal/cli/cmd/agent"
	cmdautosave "github.com/zigai/sesh/internal/cli/cmd/autosave"
	cmdconfig "github.com/zigai/sesh/internal/cli/cmd/config"
	cmddaemon "github.com/zigai/sesh/internal/cli/cmd/daemon"
	cmddoctor "github.com/zigai/sesh/internal/cli/cmd/doctor"
	cmdlogs "github.com/zigai/sesh/internal/cli/cmd/logs"
	cmdpicker "github.com/zigai/sesh/internal/cli/cmd/picker"
	cmdproject "github.com/zigai/sesh/internal/cli/cmd/project"
	cmdremote "github.com/zigai/sesh/internal/cli/cmd/remote"
	cmdsession "github.com/zigai/sesh/internal/cli/cmd/session"
	cmdsetup "github.com/zigai/sesh/internal/cli/cmd/setup"
	cmdsnapshot "github.com/zigai/sesh/internal/cli/cmd/snapshot"
	cmdtask "github.com/zigai/sesh/internal/cli/cmd/task"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/setup"
)

var (
	version               = "dev"
	commit                = "none"
	date                  = "unknown"
	dirty                 = ""
	disableCommandSorting sync.Once
)

var hookEvents = []string{
	session.EventSessionSwitchPre,
	session.EventSessionSwitchPost,
	session.EventSessionAttachPre,
	session.EventSessionAttachPost,
	session.EventTmuxStartupPost,
}

var (
	errUnknownHookEvent  = errors.New("unknown hook event")
	errNoHooksConfigured = errors.New("no hooks configured for event")
)

type hookCommandJSON struct {
	Event    string `json:"event"`
	Commands int    `json:"commands"`
}

type hooksResultJSON struct {
	TimeoutSeconds int               `json:"timeoutSeconds"`
	Events         []hookCommandJSON `json:"events"`
}

type hookRunResultJSON struct {
	Event     string `json:"event"`
	Attempted int    `json:"attempted"`
	Completed int    `json:"completed"`
	Failed    int    `json:"failed"`
	TimedOut  int    `json:"timedOut"`
	Status    string `json:"status"`
}

type keyBindingJSON struct {
	Name string `json:"name"`
	Bind string `json:"bind"`
}

func Execute() {
	ctx, cancel := context.WithCancelCause(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	done := make(chan struct{})

	go func() {
		select {
		case sig := <-signals:
			signal.Stop(signals)

			if sig == syscall.SIGTERM {
				cancel(clibase.ErrTerminated)
			} else {
				cancel(context.Canceled)
			}
		case <-done:
			signal.Stop(signals)
		}
	}()

	err := ExecuteApplication(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	if err == nil && ctx.Err() != nil {
		err = context.Cause(ctx)
	} else if errors.Is(context.Cause(ctx), clibase.ErrTerminated) &&
		clibase.OnlyErrorCauses(err, context.Canceled) {
		err = clibase.ErrTerminated
	}

	close(done)
	cancel(nil)

	if err != nil {
		os.Exit(ExitCode(err))
	}
}

func newRootCommandForArgs(args []string) *cobra.Command {
	if isFastPickerArgs(args) {
		rootCommand := newBaseRootCommand()
		rootCommand.AddCommand(cmdpicker.NewPickCommand(cmdremote.DefaultPickerRemoteFactory))

		return rootCommand
	}

	return newRootCommand()
}

func isFastPickerArgs(args []string) bool {
	if len(args) < 2 || args[0] != "pick" {
		return false
	}

	switch args[1] {
	case "ui", "popup", "keys-ui":
	default:
		return false
	}

	for _, arg := range args[2:] {
		if arg == "-h" || arg == "--help" {
			return false
		}
	}

	return true
}

func newBaseRootCommand() *cobra.Command {
	disableCommandSorting.Do(func() {
		cobra.EnableCommandSorting = false

		cmdpicker.SetBuildID(version + "-" + commit)
	})

	rootCommand := &cobra.Command{
		Use:           "sesh",
		Short:         "Session, task, and agent manager for tmux",
		SilenceUsage:  true,
		SilenceErrors: true,
		CompletionOptions: cobra.CompletionOptions{
			HiddenDefaultCmd: true,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			showVersion, err := cmd.Flags().GetBool("version")
			if err != nil {
				return oops.In("cli").
					With("operation", "read_version_flag").
					Wrapf(err, "read version flag")
			}

			if showVersion {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), versionText())
				if err != nil {
					return oops.In("cli").
						With("operation", "print_version").
						Wrapf(err, "print version")
				}

				return nil
			}

			if err := cmd.Help(); err != nil {
				return oops.In("cli").With("operation", "show_help").Wrapf(err, "show help")
			}

			return nil
		},
	}
	rootCommand.Flags().BoolP("version", "V", false, "Print version")
	rootCommand.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		if errors.Is(err, pflag.ErrHelp) {
			return NewExitError(exitCodeUsage, clibase.ErrHelpShorthand)
		}

		return err
	})
	rootCommand.PersistentFlags().String("config", "", "Explicit native TOML configuration file")
	rootCommand.PersistentFlags().
		Bool("no-config", false, "Use built-in settings without reading configuration files")
	rootCommand.PersistentFlags().String(logLevelFlag, "", "Override logging level")
	clibase.SetFlagChoices(
		rootCommand,
		logLevelFlag,
		"trace",
		"debug",
		"info",
		"warn",
		"error",
		"disabled",
	)
	rootCommand.PersistentFlags().
		Bool(setup.BindingFlag, false, "Report through tmux messages, as a key binding run by run-shell")
	_ = rootCommand.PersistentFlags().MarkHidden(setup.BindingFlag)

	return rootCommand
}

func newRootCommand() *cobra.Command {
	rootCommand := newBaseRootCommand()
	rootCommand.AddCommand(
		cmdpicker.NewPickCommand(cmdremote.DefaultPickerRemoteFactory),
		cmdsession.NewAttachCommand(),
		cmdsession.NewCommand(),
		cmdsnapshot.NewCommand(),
		cmdagent.NewCommand(),
		cmdproject.NewCommand(),
		cmdtask.NewCommand(cmdremote.DefaultPickerRemoteFactory),
		cmdautosave.NewCommand(),
		cmdremote.NewCommand(),
		newKeysCommand(),
		cmdlogs.NewCommand(),
		newHooksCommand(),
		cmdconfig.NewCommand(),
		cmdsetup.NewCommand(),
		cmddaemon.NewCommand(
			cmdautosave.NewDaemonCoordinatorCommand(),
			cmdremote.NewDaemonMonitorCommand(),
			cmdagent.NewDaemonWindowStatusCommand(),
			cmdpicker.NewDaemonCommand(cmdremote.DefaultPickerRemoteFactory),
		),
		cmddoctor.NewCommand(doctorBuild()),
	)
	rootCommand.InitDefaultHelpCmd()
	rootCommand.InitDefaultCompletionCmd()
	configureCompletionHelp(rootCommand)
	configureCommandHelp(rootCommand)

	return rootCommand
}

func newHooksCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hooks",
		Short: "Inspect and run configured lifecycle hooks",
		Long: "Inspect and run configured lifecycle hooks.\n\n" +
			"Hook configuration is validated against the same limits the workflow enforces. " +
			"Nothing runs unless an explicit event is requested.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}

			return clibase.UnknownCommandError(cmd, args[0])
		},
		RunE: clibase.RequireSubcommand,
	}

	cmd.AddCommand(
		newHooksListCommand("list", "List configured hook commands per lifecycle event", false),
		newHooksListCommand(
			"validate",
			"Validate hook configuration without running anything",
			true,
		),
		newHooksRunCommand(),
	)

	return cmd
}

func newHooksListCommand(use string, short string, validate bool) *cobra.Command {
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := clibase.CommandContext(cmd)
			return runHooksList(ctx, cmd, validate)
		},
	}

	if validate {
		cmd.Annotations = map[string]string{clibase.AnnotationOperation: "validate_hooks"}
	}

	clibase.AddJSONFlag(cmd)

	return cmd
}

func newHooksRunCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run <event>",
		Short: "Run the hooks configured for one lifecycle event",
		Long: "Run the hooks configured for one lifecycle event.\n\n" +
			"Each hook has its own deadline; a failing hook is reported " +
			"and does not silently stop the remaining ones. Cancellation stops subsequent hooks.",
		Args:        usageArgs(cobra.ExactArgs(1)),
		RunE:        runHooksRun,
		Annotations: map[string]string{clibase.AnnotationOperation: "execute_hooks"},
	}

	cmd.Flags().String("session", "", "Session name passed to the hook environment")
	cmd.Flags().String("prev-session", "", "Previous session name passed to the hook environment")
	cmd.Flags().String("source", "cli", "Invocation source passed to the hook environment")
	clibase.AddJSONFlag(cmd)

	return cmd
}

func hookEventSummary(cfg *config.Config) []hookCommandJSON {
	summary := make([]hookCommandJSON, 0, len(hookEvents))

	for _, event := range hookEvents {
		summary = append(summary, hookCommandJSON{
			Event:    event,
			Commands: len(session.CommandsForHookEvent(cfg.Hooks, event)),
		})
	}

	return summary
}

func hookTimeoutSeconds(cfg *config.Config) int {
	resolved, err := session.ResolveHookTimeout(cfg.Hooks.Timeout, "")
	if err != nil {
		return int(session.DefaultHookTimeout.Seconds())
	}

	return int(resolved.Seconds())
}

func runHooksList(ctx context.Context, cmd *cobra.Command, validate bool) error {
	cfg, err := clibase.LoadCommandConfig(ctx, cmd)
	if err != nil {
		return err
	}

	if validate {
		for _, event := range hookEvents {
			if err := session.ValidateHookConfig(cfg.Hooks, event); err != nil {
				return oops.In("cli").With("operation", "validate_hooks", "event", event).Wrap(err)
			}
		}
	}

	summary := hookEventSummary(cfg)
	timeoutSeconds := hookTimeoutSeconds(cfg)

	if clibase.JSONOutputEnabled(ctx, cmd) {
		return clibase.WriteJSONResult(
			cmd,
			hooksResultJSON{TimeoutSeconds: timeoutSeconds, Events: summary},
		)
	}

	var out []byte

	out = append(out, fmt.Sprintf("Timeout: %ds\n", timeoutSeconds)...)

	for _, event := range summary {
		out = append(out, fmt.Sprintf("%-22s %d\n", event.Event, event.Commands)...)
	}

	return writeOutput(cmd, "%s", string(out))
}

func runHooksRun(cmd *cobra.Command, args []string) error {
	hookConfig, event, err := prepareHookRun(cmd, args[0])
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	result, runErr := session.RunHooks(ctx, hookConfig, event)
	cmd.Annotations[clibase.AnnotationSuccessOwned] = "true"

	if runErr == nil && (result.Failed > 0 || result.TimedOut > 0) {
		runErr = result.Err()
	}

	return renderHookRun(cmd, event.Name, result, runErr)
}

func prepareHookRun(
	cmd *cobra.Command,
	eventName string,
) (config.HookConfig, session.HookEvent, error) {
	hookAction, phase := session.HookEventDefaults(eventName)
	if hookAction == "" {
		return config.HookConfig{}, session.HookEvent{}, NewExitError(
			exitCodeUsage,
			errUnknownHookEvent,
		)
	}

	cfg, err := clibase.LoadCommandConfig(clibase.CommandContext(cmd), cmd)
	if err != nil {
		return config.HookConfig{}, session.HookEvent{}, err
	}

	if err := session.ValidateHookConfig(cfg.Hooks, eventName); err != nil {
		return config.HookConfig{}, session.HookEvent{}, oops.In("cli").
			With("operation", "validate_hooks", "event", eventName).
			Wrap(err)
	}

	if len(session.CommandsForHookEvent(cfg.Hooks, eventName)) == 0 {
		return config.HookConfig{}, session.HookEvent{}, NewExitError(
			exitCodeGeneral,
			errNoHooksConfigured,
		)
	}

	return cfg.Hooks, hookEventFromFlags(cmd, eventName, hookAction, phase), nil
}

func renderHookRun(
	cmd *cobra.Command,
	eventName string,
	result session.HookResult,
	runErr error,
) error {
	if clibase.JSONOutputEnabled(clibase.CommandContext(cmd), cmd) {
		payload := hookRunResultJSON{
			Event:     eventName,
			Attempted: result.Attempted,
			Completed: result.Completed,
			Failed:    result.Failed,
			TimedOut:  result.TimedOut,
			Status:    hookRunStatus(result),
		}

		if runErr != nil {
			return clibase.WriteJSONResultError(cmd, payload, runErr)
		}

		return clibase.WriteJSONResult(cmd, payload)
	}

	summary := fmt.Sprintf(
		"Hooks %s: attempted %d, completed %d, failed %d, timed out %d (%s)\n",
		eventName,
		result.Attempted,
		result.Completed,
		result.Failed,
		result.TimedOut,
		hookRunStatus(result),
	)

	if runErr != nil {
		if _, err := fmt.Fprint(cmd.ErrOrStderr(), summary); err != nil {
			return errors.Join(err, runErr)
		}

		return oops.In("cli").With("operation", "run_hooks", "event", eventName).Wrap(runErr)
	}

	return writeOutput(cmd, "%s", summary)
}

func hookEventFromFlags(
	cmd *cobra.Command,
	eventName string,
	hookAction string,
	phase string,
) session.HookEvent {
	sessionName, _ := cmd.Flags().GetString("session")
	prevSession, _ := cmd.Flags().GetString("prev-session")
	source, _ := cmd.Flags().GetString("source")

	return session.HookEvent{
		Name:          eventName,
		Phase:         phase,
		Action:        hookAction,
		PrevSession:   prevSession,
		Session:       sessionName,
		PrevSessionID: "",
		SessionID:     "",
		Source:        source,
	}
}

func hookRunStatus(result session.HookResult) string {
	switch {
	case result.Failed > 0 || result.TimedOut > 0:
		return "degraded"

	case result.Completed == result.Attempted && result.Attempted > 0:
		return "ok"
	default:
		return "partial"
	}
}

func newKeysCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "keys",
		Short: "List the session picker key bindings",
		Long: "List the key bindings used inside the session picker.\n\n" +
			"Bindings are read from configuration; this command does not modify any tmux key table. " +
			"Use 'sesh setup tmux' to register the sesh tmux bindings.",
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error { return runKeysList(cmd) },
	}

	clibase.AddJSONFlag(cmd)

	return cmd
}

func keyBindings(cfg *config.Config) ([]keyBindingJSON, error) {
	keys := cfg.Keys

	bindings := []keyBindingJSON{
		{Name: "help", Bind: keys.Help},
		{Name: "cycle_mode", Bind: keys.CycleMode},
		{Name: "agent_sort", Bind: keys.AgentSort},
		{Name: "menu", Bind: keys.Menu},
		{Name: "inbox_group", Bind: keys.InboxGroup},
		{Name: "page_up", Bind: keys.PageUp},
		{Name: "page_down", Bind: keys.PageDown},
		{Name: "top", Bind: keys.Top},
		{Name: "bottom", Bind: keys.Bottom},
	}

	for name, letter := range keys.Sessions {
		bindings = append(
			bindings,
			keyBindingJSON{Name: "sessions." + name, Bind: keys.PickerSessionKey(letter)},
		)
	}

	actions, err := action.Bindings(cfg)
	if err != nil {
		return nil, err
	}

	for _, binding := range action.SurfaceBindings(actions, action.SurfacePicker) {
		bindings = append(bindings, keyBindingJSON{Name: string(binding.Action), Bind: binding.Key})
	}

	sort.SliceStable(bindings, func(i, j int) bool { return bindings[i].Name < bindings[j].Name })

	return bindings, nil
}

func runKeysList(cmd *cobra.Command) error {
	cfg, err := clibase.LoadCommandConfig(cmd.Context(), cmd)
	if err != nil {
		return err
	}

	bindings, err := keyBindings(cfg)
	if err != nil {
		return err
	}

	if clibase.JSONOutputEnabled(clibase.CommandContext(cmd), cmd) {
		return clibase.WriteJSONResult(cmd, struct {
			Bindings []keyBindingJSON `json:"bindings"`
		}{Bindings: bindings})
	}

	width := 0
	for _, binding := range bindings {
		width = max(width, len(binding.Name))
	}

	var out []byte

	for _, binding := range bindings {
		out = append(out, fmt.Sprintf("%-*s %s\n", width, binding.Name, binding.Bind)...)
	}

	return writeOutput(cmd, "%s", string(out))
}
