package logs

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"regexp/syntax"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/spf13/cobra"

	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/tui/logview"
)

const defaultLogLines = logview.DefaultLogLines

var (
	errInvalidFilterLogLevel = errors.New(
		"invalid log level: expected trace, debug, info, warn, or error",
	)
	errInvalidTimeFilter = errors.New(
		"invalid time filter: expected duration (e.g. 15m, 2h, 1d, 1w), 'today', 'yesterday', or date/time",
	)
	errInvalidLinesCount = errors.New(
		"invalid line count: expected an integer from 0 to 100000",
	)
	errTimeOrderInvalid = errors.New(
		"invalid time filter: --since must not be after --until",
	)
	errAllAndLinesExclusive = errors.New(
		"--all and --lines cannot be used together",
	)
	errWatchAndUntilExclusive = errors.New(
		"--watch and --until cannot be used together",
	)
	errIgnoreCaseRequiresGrep = errors.New(
		"--ignore-case requires --grep",
	)
	errInvertMatchRequiresGrep = errors.New(
		"--invert-match requires --grep",
	)
	errRelativeAndUTCExclusive = errors.New(
		"--relative and --utc cannot be used together",
	)
	errPrettyRequiresJSON = errors.New(
		"--pretty requires --json",
	)
	errJSONIncompatibleDisplay = errors.New(
		"--verbose, --relative, and --no-wrap cannot be used with --json",
	)
	errInvalidComponentFilter = errors.New(
		"invalid component filter: component name cannot be empty",
	)
	errInvalidFieldFilter = errors.New(
		"invalid field filter: expected key=value or key!=value",
	)
	errInvalidGrepPattern = errors.New(
		"invalid grep pattern",
	)
	errClearConfirmationRequired = errors.New(
		"clearing diagnostic logs requires --yes in non-interactive mode",
	)

	knownComponents = []string{
		"agents",
		"cli",
		"daemon",
		"hooks",
		"logging",
		"picker",
		"remote",
		"remote_bridge",
		"remote_monitor",
		"session",
		"setup",
		"snapshot",
		"task",
		"tmux",
		"tui",
		"work",
	}

	isTerminalInput = clibase.IsTerminalInput
)

type parsedOptionsKey struct{}

func NewCommand() *cobra.Command {
	return newLogsCommand()
}

func PrepareCommand(cmd *cobra.Command) error {
	opts, err := parseLogsOptions(cmd)
	if err != nil {
		return err
	}

	cmd.SetContext(context.WithValue(clibase.CommandContext(cmd), parsedOptionsKey{}, opts))

	return nil
}

func newLogsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Display diagnostic logs",
		Long: "Display diagnostic logs from the native persistent log file.\n\n" +
			"By default, the 50 most recent records are shown in local time. " +
			"Use --json for raw JSON Lines output.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}

			return clibase.UnknownCommandError(cmd, args[0])
		},
		Annotations: map[string]string{
			clibase.AnnotationStreaming: "true",
		},
		RunE: runLogs,
	}

	addLogsViewFlags(cmd)
	cmd.AddCommand(newLogsPathCommand(), newLogsClearCommand())

	return cmd
}

func addLogsViewFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.SortFlags = false

	flags.BoolP("watch", "w", false, "Continue displaying new log records")
	flags.IntP(
		"lines",
		"n",
		defaultLogLines,
		"Most recent lines to display (0 for none, max 100000)",
	)
	flags.BoolP("all", "a", false, "Display all historical log lines without limit")

	addLogsFilterFlags(cmd)
	addLogsOutputFlags(cmd)
}

func addLogsFilterFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.StringP("level", "l", "", "Minimum log level")
	clibase.SetFlagChoices(cmd, "level", "trace", "debug", "info", "warn", "error")
	flags.StringSliceP(
		"component",
		"c",
		nil,
		"Include only matching components (repeatable or comma-separated)",
	)
	flags.StringSlice(
		"exclude-component",
		nil,
		"Exclude matching components (repeatable or comma-separated)",
	)

	_ = cmd.RegisterFlagCompletionFunc(
		"component",
		cobra.FixedCompletions(knownComponents, cobra.ShellCompDirectiveNoFileComp),
	)
	_ = cmd.RegisterFlagCompletionFunc(
		"exclude-component",
		cobra.FixedCompletions(knownComponents, cobra.ShellCompDirectiveNoFileComp),
	)

	flags.StringArray(
		"field",
		nil,
		"Match structured field (key=value or key!=value, repeatable)",
	)
	flags.StringP(
		"since",
		"s",
		"",
		"Records at or after a duration (15m, 2h, 1d, 1w), today, yesterday, or timestamp",
	)
	flags.String(
		"until",
		"",
		"Records at or before a duration, today, yesterday, or timestamp",
	)
	flags.StringP("grep", "g", "", "Match records against a regular expression")
	flags.BoolP("ignore-case", "i", false, "Ignore case when matching --grep")
	flags.Bool("invert-match", false, "Select records that do not match --grep")
	clibase.SetFlagGroup(
		cmd,
		"Filter",
		"level",
		"component",
		"exclude-component",
		"field",
		"since",
		"until",
		"grep",
		"ignore-case",
		"invert-match",
	)
}

func addLogsOutputFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.BoolP("verbose", "v", false, "Show all structured fields without compact pruning")
	flags.Bool("relative", false, "Show relative timestamps (e.g. 2m ago, just now)")
	flags.Bool("utc", false, "Use UTC instead of local time for display and time filters")
	flags.Bool("no-wrap", false, "Do not wrap long lines to terminal width")
	flags.Bool("json", false, "Emit raw JSON Lines records")
	flags.Bool("pretty", false, "Pretty-print --json output")
	clibase.SetFlagGroup(
		cmd,
		"Output",
		"verbose",
		"relative",
		"utc",
		"no-wrap",
		"json",
		"pretty",
	)
}

func newLogsPathCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "path",
		Short: "Print the diagnostic log file path",
		Args:  clibase.UsageArgs(cobra.NoArgs),
		RunE:  runLogsPath,
	}

	clibase.AddJSONFlag(cmd)

	return cmd
}

func newLogsClearCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "clear",
		Short: "Truncate the active log file and remove rotated backups",
		Args:  clibase.UsageArgs(cobra.NoArgs),
		RunE:  runLogsClear,
	}

	cmd.Flags().BoolP("yes", "y", false, "Clear logs without prompting for confirmation")
	clibase.AddJSONFlag(cmd)

	return cmd
}

func validateExclusiveFlags(cmd *cobra.Command) error {
	if getBoolFlag(cmd, "all") && cmd.Flags().Changed("lines") {
		return clibase.NewSafeExitError(clibase.ExitCodeUsage, errAllAndLinesExclusive)
	}

	if getBoolFlag(cmd, "watch") && cmd.Flags().Changed("until") {
		return clibase.NewSafeExitError(clibase.ExitCodeUsage, errWatchAndUntilExclusive)
	}

	if err := validateGrepFlags(cmd); err != nil {
		return err
	}

	return validateDisplayFlags(cmd)
}

func validateGrepFlags(cmd *cobra.Command) error {
	if cmd.Flags().Changed("grep") {
		return nil
	}

	if getBoolFlag(cmd, "ignore-case") {
		return clibase.NewSafeExitError(clibase.ExitCodeUsage, errIgnoreCaseRequiresGrep)
	}

	if getBoolFlag(cmd, "invert-match") {
		return clibase.NewSafeExitError(clibase.ExitCodeUsage, errInvertMatchRequiresGrep)
	}

	return nil
}

func validateDisplayFlags(cmd *cobra.Command) error {
	if getBoolFlag(cmd, "relative") && getBoolFlag(cmd, "utc") {
		return clibase.NewSafeExitError(clibase.ExitCodeUsage, errRelativeAndUTCExclusive)
	}

	rawJSON := getBoolFlag(cmd, "json")
	if getBoolFlag(cmd, "pretty") && !rawJSON {
		return clibase.NewSafeExitError(clibase.ExitCodeUsage, errPrettyRequiresJSON)
	}

	if !rawJSON {
		return nil
	}

	if getBoolFlag(cmd, "verbose") || getBoolFlag(cmd, "relative") || getBoolFlag(cmd, "no-wrap") {
		return clibase.NewSafeExitError(clibase.ExitCodeUsage, errJSONIncompatibleDisplay)
	}

	return nil
}

func parseLogsOptions(cmd *cobra.Command) (logview.Options, error) {
	if err := validateExclusiveFlags(cmd); err != nil {
		return logview.Options{}, err
	}

	opts := logview.Options{
		Raw:               getBoolFlag(cmd, "json"),
		Pretty:            getBoolFlag(cmd, "pretty"),
		Watch:             getBoolFlag(cmd, "watch"),
		Color:             clibase.ColorOutput(cmd),
		Verbose:           getBoolFlag(cmd, "verbose"),
		Relative:          getBoolFlag(cmd, "relative"),
		UTC:               getBoolFlag(cmd, "utc"),
		NoWrap:            getBoolFlag(cmd, "no-wrap"),
		Width:             clibase.CommandOutputWidth(cmd),
		Lines:             defaultLogLines,
		All:               false,
		Level:             zerolog.NoLevel,
		HasLevel:          false,
		Components:        nil,
		ExcludeComponents: nil,
		Fields:            nil,
		Since:             time.Time{},
		HasSince:          false,
		Until:             time.Time{},
		HasUntil:          false,
		Grep:              nil,
		InvertGrep:        getBoolFlag(cmd, "invert-match"),
		BackupCount:       0,
		HasBackupCount:    false,
	}

	if err := parseLogsLinesOptions(cmd, &opts); err != nil {
		return logview.Options{}, clibase.NewSafeExitError(clibase.ExitCodeUsage, err)
	}

	if err := parseLogsFilterOptions(cmd, &opts); err != nil {
		return logview.Options{}, clibase.NewSafeExitError(clibase.ExitCodeUsage, err)
	}

	if err := parseLogsTimeOptions(cmd, &opts); err != nil {
		return logview.Options{}, err
	}

	return opts, nil
}

func parseLogsLinesOptions(cmd *cobra.Command, opts *logview.Options) error {
	switch {
	case getBoolFlag(cmd, "all"):
		opts.All = true
		opts.Lines = 0
	case cmd.Flags().Changed("lines"):
		lines, err := cmd.Flags().GetInt("lines")
		if err != nil || lines < 0 || lines > logging.MaxRetainedLogRecords {
			return errInvalidLinesCount
		}

		opts.Lines = lines
	}

	return nil
}

func parseLogsFilterOptions(cmd *cobra.Command, opts *logview.Options) error {
	if err := parseLogsLevelOption(cmd, opts); err != nil {
		return err
	}

	components, err := parseComponentFlag(cmd, "component")
	if err != nil {
		return err
	}

	opts.Components = components

	excluded, err := parseComponentFlag(cmd, "exclude-component")
	if err != nil {
		return err
	}

	opts.ExcludeComponents = excluded

	fields, err := parseFieldFlags(cmd)
	if err != nil {
		return err
	}

	opts.Fields = fields

	return parseLogsGrepOption(cmd, opts)
}

func parseLogsLevelOption(cmd *cobra.Command, opts *logview.Options) error {
	rawLevel := getStringFlag(cmd, "level")
	if rawLevel == "" {
		return nil
	}

	level, err := parseFilterLogLevel(rawLevel)
	if err != nil {
		return err
	}

	opts.Level = level
	opts.HasLevel = true

	return nil
}

func parseFilterLogLevel(value string) (zerolog.Level, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if normalized == "warning" {
		normalized = "warn"
	}

	level, err := zerolog.ParseLevel(normalized)
	if err != nil || level > zerolog.ErrorLevel || level < zerolog.TraceLevel {
		return zerolog.NoLevel, errInvalidFilterLogLevel
	}

	return level, nil
}

func parseComponentFlag(cmd *cobra.Command, name string) ([]string, error) {
	if !cmd.Flags().Changed(name) {
		return nil, nil
	}

	raw, err := cmd.Flags().GetStringSlice(name)
	if err != nil || len(raw) == 0 {
		return nil, errInvalidComponentFilter
	}

	result := make([]string, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.ToLower(strings.TrimSpace(entry))
		if trimmed == "" {
			return nil, errInvalidComponentFilter
		}

		result = append(result, trimmed)
	}

	return result, nil
}

func parseFieldFlags(cmd *cobra.Command) ([]logging.FieldFilter, error) {
	if !cmd.Flags().Changed("field") {
		return nil, nil
	}

	raw, err := cmd.Flags().GetStringArray("field")
	if err != nil {
		return nil, errInvalidFieldFilter
	}

	filters := make([]logging.FieldFilter, 0, len(raw))
	for _, entry := range raw {
		filter, parseErr := parseFieldFilter(entry)
		if parseErr != nil {
			return nil, parseErr
		}

		filters = append(filters, filter)
	}

	return filters, nil
}

func parseFieldFilter(raw string) (logging.FieldFilter, error) {
	eq := strings.IndexByte(raw, '=')
	if eq <= 0 {
		return logging.FieldFilter{}, errInvalidFieldFilter
	}

	negate := false
	keyPart := raw[:eq]

	if strings.HasSuffix(keyPart, "!") {
		negate = true
		keyPart = strings.TrimSuffix(keyPart, "!")
	}

	key := strings.TrimSpace(keyPart)
	if key == "" {
		return logging.FieldFilter{}, errInvalidFieldFilter
	}

	return logging.FieldFilter{
		Key:    key,
		Value:  raw[eq+1:],
		Negate: negate,
	}, nil
}

func parseLogsGrepOption(cmd *cobra.Command, opts *logview.Options) error {
	rawGrep := getStringFlag(cmd, "grep")
	if rawGrep == "" {
		return nil
	}

	if _, err := regexp.Compile(rawGrep); err != nil {
		return formatGrepCompileError(err)
	}

	pattern := rawGrep
	if getBoolFlag(cmd, "ignore-case") {
		pattern = "(?i)(?:" + rawGrep + ")"
	}

	rx, err := regexp.Compile(pattern)
	if err != nil {
		return formatGrepCompileError(err)
	}

	opts.Grep = rx

	return nil
}

func formatGrepCompileError(err error) error {
	if syntaxErr, ok := errors.AsType[*syntax.Error](err); ok {
		return fmt.Errorf("%w: %s", errInvalidGrepPattern, syntaxErr.Code)
	}

	return errInvalidGrepPattern
}

func parseLogsTimeOptions(cmd *cobra.Command, opts *logview.Options) error {
	now := time.Now()

	loc := now.Location()
	if opts.UTC {
		loc = time.UTC
	}

	rawSince := getStringFlag(cmd, "since")
	if rawSince != "" {
		since, err := parseTimeFilter(rawSince, now, loc)
		if err != nil {
			return clibase.NewSafeExitError(clibase.ExitCodeUsage, err)
		}

		opts.Since = since
		opts.HasSince = true
	}

	rawUntil := getStringFlag(cmd, "until")
	if rawUntil != "" {
		until, err := parseTimeFilter(rawUntil, now, loc)
		if err != nil {
			return clibase.NewSafeExitError(clibase.ExitCodeUsage, err)
		}

		opts.Until = until
		opts.HasUntil = true
	}

	if opts.HasSince && opts.HasUntil && opts.Since.After(opts.Until) {
		return clibase.NewSafeExitError(clibase.ExitCodeUsage, errTimeOrderInvalid)
	}

	return nil
}

func runLogs(cmd *cobra.Command, _ []string) error {
	ctx := clibase.CommandContext(cmd)
	if err := ctx.Err(); err != nil {
		return oops.In("cli").With("operation", "read_logs").Wrap(err)
	}

	opts, ok := ctx.Value(parsedOptionsKey{}).(logview.Options)
	if !ok {
		var err error

		opts, err = parseLogsOptions(cmd)
		if err != nil {
			return err
		}
	}

	cfg, err := clibase.LoadCommandConfig(ctx, cmd)
	if err != nil {
		return err
	}

	path, err := config.GetLogFile(cfg)
	if err != nil {
		return oops.In("cli").With("operation", "resolve_log_file").Wrap(err)
	}

	opts.BackupCount = cfg.Settings.LogBackups
	opts.HasBackupCount = true

	if err := logview.DisplayRetainedLogs(
		ctx,
		cmd.OutOrStdout(),
		cmd.ErrOrStderr(),
		path,
		opts,
	); err != nil {
		return oops.In("cli").With("operation", "display_logs").Wrap(err)
	}

	return nil
}

func runLogsPath(cmd *cobra.Command, _ []string) error {
	ctx := clibase.CommandContext(cmd)
	if err := ctx.Err(); err != nil {
		return oops.In("cli").With("operation", "resolve_log_file").Wrap(err)
	}

	cfg, err := clibase.LoadCommandConfig(ctx, cmd)
	if err != nil {
		return err
	}

	path, err := config.GetLogFile(cfg)
	if err != nil {
		return oops.In("cli").With("operation", "resolve_log_file").Wrap(err)
	}

	if clibase.JSONOutputEnabled(ctx, cmd) {
		return clibase.WriteJSONResult(cmd, map[string]any{"path": path})
	}

	return clibase.WriteLine(cmd, path)
}

func runLogsClear(cmd *cobra.Command, _ []string) error {
	ctx := clibase.CommandContext(cmd)
	if err := ctx.Err(); err != nil {
		return oops.In("cli").With("operation", "truncate_logs").Wrap(err)
	}

	confirmed, err := confirmLogsClear(cmd)
	if err != nil {
		return err
	}

	if !confirmed {
		return nil
	}

	cfg, err := clibase.LoadCommandConfig(ctx, cmd)
	if err != nil {
		return err
	}

	path, err := config.GetLogFile(cfg)
	if err != nil {
		return oops.In("cli").With("operation", "resolve_log_file").Wrap(err)
	}

	if err := logging.Truncate(ctx, path); err != nil {
		return oops.In("cli").
			Code("logging_failed").
			With("operation", "truncate_logs").
			Wrap(err)
	}

	if clibase.JSONOutputEnabled(ctx, cmd) {
		return clibase.WriteJSONResult(cmd, map[string]any{"cleared": true, "path": path})
	}

	return clibase.WriteLine(cmd, "Cleared diagnostic log")
}

func confirmLogsClear(cmd *cobra.Command) (bool, error) {
	if getBoolFlag(cmd, "yes") {
		return true, nil
	}

	if clibase.JSONOutputEnabled(clibase.CommandContext(cmd), cmd) ||
		!isTerminalInput(cmd.InOrStdin()) {
		return false, clibase.NewSafeExitError(clibase.ExitCodeUsage, errClearConfirmationRequired)
	}

	promptOut := cmd.ErrOrStderr()
	if termFile, ok := clibase.TerminalFile(promptOut); ok {
		promptOut = termFile
	}

	if _, err := fmt.Fprint(
		promptOut,
		"Clear diagnostic log and rotated backups? [y/N] ",
	); err != nil {
		return false, clibase.CommandOutputError(err)
	}

	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, oops.In("cli").With("operation", "confirm_clear").Wrap(err)
	}

	answer := strings.ToLower(strings.TrimSpace(line))
	if answer == "y" || answer == "yes" {
		return true, nil
	}

	if _, writeErr := fmt.Fprintln(promptOut, "Aborted."); writeErr != nil {
		return false, clibase.CommandOutputError(writeErr)
	}

	return false, nil
}

func getBoolFlag(cmd *cobra.Command, name string) bool {
	if cmd == nil || cmd.Flags().Lookup(name) == nil {
		return false
	}

	val, err := cmd.Flags().GetBool(name)

	return err == nil && val
}

func getStringFlag(cmd *cobra.Command, name string) string {
	if cmd == nil || cmd.Flags().Lookup(name) == nil {
		return ""
	}

	val, _ := cmd.Flags().GetString(name)

	return val
}
