package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/spf13/cobra"

	"github.com/zigai/sesh/internal/cli/clibase"
	cmdlogs "github.com/zigai/sesh/internal/cli/cmd/logs"
	cmdsession "github.com/zigai/sesh/internal/cli/cmd/session"
	cmdsnapshot "github.com/zigai/sesh/internal/cli/cmd/snapshot"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/errorstep"
	"github.com/zigai/sesh/internal/logging"
)

const (
	maxCommandOutput = 32 << 20
	logLevelFlag     = "log-level"
)

var (
	errCommandOutputLimit = errors.New("command output exceeds limit")
	errLogLevelFlag       = errors.New(
		"invalid --log-level: expected trace, debug, info, warn, error, or disabled",
	)

	// Operations that log their own start record, so the runtime does not log "command started".
	operationLogsOwnStart = map[string]bool{
		"save":    true,
		"restore": true,
		"prune":   true,
		"gc":      true,
	}

	namedOperations = map[string]bool{
		"verify":  true,
		"list":    true,
		"history": true,
		"prune":   true,
		"gc":      true,
		"doctor":  true,
	}
)

type logSink interface {
	zerolog.LevelWriter
	Logger() zerolog.Logger
	SetLevel(level zerolog.Level)
	Close() error
}

// deferredLogSink stands in for the log file while settings.log_level is disabled, so a command
// touches no file unless a reload enables logging. Loggers obtained from it before the reload start
// writing once it opens the file.
type deferredLogSink struct {
	//exhaustruct:optional
	mu sync.Mutex
	//exhaustruct:optional
	level atomic.Int32

	open    func() (logSink, error)
	sink    logSink
	openErr error
	closed  bool
	logger  zerolog.Logger
}

type commandRuntime struct {
	cmd         *cobra.Command
	sink        logSink
	operation   string
	output      *commandBuffer
	diagnostics *commandBuffer
	started     time.Time
}

type commandResultError = clibase.CommandResultError

type commandBuffer struct {
	buffer    bytes.Buffer
	output    io.Writer
	failed    bool
	streaming bool
}

func (b *commandBuffer) Write(data []byte) (int, error) {
	if b.streaming {
		if b.output == nil {
			return len(data), nil
		}

		n, err := b.output.Write(data)
		if err == nil && n != len(data) {
			err = io.ErrShortWrite
		}

		return n, commandOutputError(err)
	}

	if len(data) > maxCommandOutput-b.buffer.Len() {
		b.failed = true
		return 0, errCommandOutputLimit
	}

	n, err := b.buffer.Write(data)

	return n, commandOutputError(err)
}

func (b *commandBuffer) Bytes() []byte { return b.buffer.Bytes() }

func (b *commandBuffer) Fd() uintptr {
	if file, ok := b.output.(fileDescriptor); ok {
		return file.Fd()
	}

	return ^uintptr(0)
}

func (b *commandBuffer) Unwrap() io.Writer {
	return b.output
}

func (b *commandBuffer) File() *os.File {
	if file, ok := b.output.(*os.File); ok {
		return file
	}

	return nil
}

func ExecuteApplication(
	ctx context.Context,
	args []string,
	input io.Reader,
	stdout io.Writer, stderr io.Writer,
) error {
	//nolint:contextcheck // Command construction is context-free; ExecuteContextC supplies the caller context.
	root := newRootCommandForArgs(args)
	root.SetContext(ctx)
	root.SetArgs(args)
	root.SetIn(input)

	var output, diagnostics commandBuffer

	output.output = stdout
	diagnostics.output = stderr
	root.SetOut(&output)
	root.SetErr(&diagnostics)

	runtime := commandRuntime{
		cmd:         root,
		sink:        nil,
		operation:   "",
		output:      &output,
		diagnostics: &diagnostics,
		started:     time.Time{},
	}
	root.PersistentPreRunE = runtime.prepare
	ctx = clibase.ContextWithRawArgs(ctx, args)

	defer runtime.recoverPanic()

	executed, runErr := root.ExecuteContextC(ctx)
	if executed == nil {
		executed = root
	}

	if output.failed || diagnostics.failed {
		runErr = errors.Join(runErr, errCommandOutputLimit)
	}

	closeErr := runtime.finish(runErr)

	err := publishCommandOutput(
		ctx,
		executed,
		&output,
		&diagnostics,
		stdout,
		stderr,
		runErr,
		closeErr,
	)
	if showBindingFailureMessage(ctx, executed, err) {
		return nil
	}

	return err
}

func (r *commandRuntime) prepare(cmd *cobra.Command, args []string) error {
	r.cmd = cmd
	if err := validateFlags(cmd); err != nil {
		return clibase.NewSafeExitError(exitCodeUsage, err)
	}

	if cmd.Annotations != nil && cmd.Annotations[clibase.AnnotationStreaming] == "true" {
		return r.prepareStreaming(cmd)
	}

	r.operation = commandOperation(cmd)
	if err := validateCommandBeforeConfig(cmd, args); err != nil {
		return err
	}

	if r.operation != "" && cmd.Annotations[clibase.AnnotationSkipRuntimeSetup] != "true" {
		if err := r.setupLogging(cmd); err != nil {
			return err
		}
	}

	if commandUsesLiveIO(cmd) {
		if r.output != nil {
			r.output.streaming = true
		}

		if r.diagnostics != nil {
			r.diagnostics.streaming = true
		}
	}

	return nil
}

func validateFlags(cmd *cobra.Command) error {
	if err := cmd.ValidateRequiredFlags(); err != nil {
		return err
	}

	if err := cmd.ValidateFlagGroups(); err != nil {
		return err
	}

	if path, _ := cmd.Flags().GetString("config"); path == "" && cmd.Flags().Changed("config") {
		return clibase.ErrConfigPathEmpty
	}

	if _, _, err := flagLogLevel(cmd); err != nil {
		return err
	}

	return nil
}

// flagLogLevel returns the level given with --log-level, and whether the flag was given.
func flagLogLevel(cmd *cobra.Command) (zerolog.Level, bool, error) {
	flag := cmd.Flags().Lookup(logLevelFlag)
	if flag == nil || !flag.Changed {
		return zerolog.NoLevel, false, nil
	}

	level, err := logging.ParseLevel(flag.Value.String())
	if err != nil {
		return zerolog.NoLevel, false, oops.In("cli").
			With("operation", "validate_flags").
			With("value", flag.Value.String()).
			Wrap(errLogLevelFlag)
	}

	return level, true, nil
}

func commandUsesLiveIO(cmd *cobra.Command) bool {
	if cmd.Annotations[clibase.AnnotationLiveIO] == "true" {
		return true
	}

	if cmd.Parent() == nil || !getBoolFlag(cmd, "pick") {
		return false
	}

	return cmd.Name() == "restore" && cmd.Parent().Name() == "snapshot"
}

func (r *commandRuntime) prepareStreaming(cmd *cobra.Command) error {
	if err := cmdlogs.PrepareCommand(cmd); err != nil {
		return err
	}

	if r.output != nil {
		r.output.streaming = true
	}

	if r.diagnostics != nil {
		r.diagnostics.streaming = true
	}

	return nil
}

func getBoolFlag(cmd *cobra.Command, name string) bool {
	if cmd == nil || cmd.Flags().Lookup(name) == nil {
		return false
	}

	val, _ := cmd.Flags().GetBool(name)

	return val
}

func (r *commandRuntime) setupLogging(cmd *cobra.Command) error {
	flagLevel, levelFromFlag, err := flagLogLevel(cmd)
	if err != nil {
		return err
	}

	cfg, err := clibase.LoadCommandConfig(cmd.Context(), cmd)
	if err != nil {
		level := zerolog.InfoLevel
		if levelFromFlag {
			level = flagLevel
		}

		return errors.Join(err, r.openLog(cmd, config.DefaultConfig(), level, levelFromFlag))
	}

	level := flagLevel
	if !levelFromFlag {
		level, err = logging.ParseLevel(cfg.Settings.LogLevel)
		if err != nil {
			return oops.In("cli").With("operation", "configure_logging").Wrap(err)
		}
	}

	if level == zerolog.Disabled {
		if levelFromFlag {
			logger := zerolog.Nop()
			cmd.SetContext(logger.WithContext(cmd.Context()))

			return nil
		}

		r.sink = newDeferredLogSink(func() (logSink, error) { return openLogSink(cmd, cfg) })
		r.attachLog(cmd, false)

		return nil
	}

	if err := r.openLog(cmd, cfg, level, levelFromFlag); err != nil {
		return err
	}

	if !operationLogsOwnStart[r.operation] {
		logger := r.logger()
		logger.Info().
			Str("component", "cli").
			Str("operation", r.operation).
			Str("status", "started").
			Msg("command started")
	}

	return nil
}

func (r *commandRuntime) openLog(
	cmd *cobra.Command,
	cfg *config.Config,
	level zerolog.Level,
	levelFromFlag bool,
) error {
	sink, err := openLogSink(cmd, cfg)
	if err != nil {
		return err
	}

	r.sink = sink
	r.sink.SetLevel(level)
	r.attachLog(cmd, levelFromFlag)

	return nil
}

func (r *commandRuntime) attachLog(cmd *cobra.Command, levelFromFlag bool) {
	logger := r.logger()

	ctx := logger.WithContext(cmd.Context())
	if !levelFromFlag {
		ctx = clibase.WithLogLevelSetter(ctx, r.sink.SetLevel)
	}

	cmd.SetContext(ctx)

	r.started = time.Now()
}

func (r *commandRuntime) logger() zerolog.Logger {
	fields := r.sink.Logger().With().Int("pid", os.Getpid()).Str("version", version)
	if r.cmd != nil {
		fields = fields.Str("socket", clibase.ResolveSocket(r.cmd))
		if id := r.cmd.Annotations[clibase.AnnotationAction]; id != "" {
			fields = fields.Str("action", id)
		}
	}

	return fields.Logger()
}

func (r *commandRuntime) finish(err error) error {
	if r.sink == nil {
		return nil
	}

	if r.ownsOutcome(err) {
		r.logOutcome(err)
	}

	if closeErr := r.sink.Close(); closeErr != nil {
		return oops.In("cli").
			Code("logging_failed").
			With("operation", "finalize_logging").
			Wrap(closeErr)
	}

	return nil
}

func (r *commandRuntime) logOutcome(err error) {
	duration := time.Since(r.started).Milliseconds()
	logger := r.logger()

	if err == nil {
		logger.Info().Str("component", "cli").Str("operation", r.operation).Str("status", "ok").
			Int64("duration_ms", duration).Msg("command finished")

		return
	}

	if clibase.OnlyErrorCauses(err, context.Canceled, clibase.ErrTerminated) {
		logger.Info().
			Str("component", "cli").
			Str("operation", r.operation).
			Str("status", "canceled").
			Int64("duration_ms", duration).
			Msg("command canceled")

		return
	}

	event := logger.Error().
		Str("component", "cli").
		Str("operation", r.operation).
		Str("status", "failed").
		Str("reason", clibase.JSONErrorCode(err)).
		Int64("duration_ms", duration).
		Func(logging.Cause(err))

	if step, ok := errorstep.Owned(err, "cli"); ok {
		event = event.Str("failed_step", step.Operation)
	}

	if step, ok := errorstep.Owned(err, "snapshot.store"); ok {
		event = event.Str("store_step", step.Operation)
	}

	event.Msg("command failed")
}

// recoverPanic records a panic in the log and flushes the sink before letting the panic continue,
// so a crash in a command still leaves its cause in the log file.
func (r *commandRuntime) recoverPanic() {
	recovered := recover()
	if recovered == nil {
		return
	}

	if r.sink != nil {
		logger := r.logger()
		logger.Error().
			Str("component", "cli").
			Str("operation", r.operation).
			Str("status", "failed").
			Str("reason", "panic").
			Func(logging.PanicFields(recovered, debug.Stack())).
			Msg("command panicked")

		// The process is about to crash with the panic itself; a close failure has nowhere to go.
		_ = r.sink.Close()
	}

	panic(recovered)
}

func (r *commandRuntime) ownsOutcome(err error) bool {
	if err == nil && r.cmd != nil && r.cmd.Annotations[clibase.AnnotationSuccessOwned] == "true" {
		return false
	}

	return !commandOutcomeLogged(err)
}

func commandOperation(cmd *cobra.Command) string {
	if operation := cmd.Annotations[clibase.AnnotationOperation]; operation != "" {
		return operation
	}

	parent := cmd.Parent()
	if parent == nil || !namedOperations[cmd.Name()] {
		return ""
	}

	if parent.Name() == "snapshot" || parent == cmd.Root() {
		return cmd.Name()
	}

	return ""
}

func validateCommandBeforeConfig(cmd *cobra.Command, args []string) error {
	if err := cmdsnapshot.ValidateSnapshotCommand(cmd, args); err != nil {
		return err
	}

	if cmd.Parent() == nil || cmd.Parent().Name() != "session" ||
		cmd.Parent().Parent() != cmd.Root() {
		return nil
	}

	switch cmd.Name() {
	case "list":
		return cmdsession.ValidateListCommand(cmd, args)
	case "scrollback":
		return cmdsession.ValidateScrollbackCommand(cmd, args)
	default:
		return nil
	}
}

func publishCommandOutput(
	ctx context.Context,
	cmd *cobra.Command,
	output *commandBuffer, diagnostics *commandBuffer,
	stdout io.Writer, stderr io.Writer,
	runErr error, closeErr error,
) error {
	if bindingDiscardsReport(ctx, cmd, output) {
		stdout = io.Discard
	}

	cmd.SetOut(stdout)
	cmd.SetErr(stderr)

	resultErr := errors.Join(runErr, closeErr)
	if closeErr != nil && clibase.JSONOutputEnabled(ctx, cmd) && !output.streaming {
		return publishFinalizationFailure(ctx, cmd, output, runErr, closeErr)
	}

	if copyErr := copyStagedBuffers(output, diagnostics, stdout, stderr, runErr); copyErr != nil {
		return errors.Join(resultErr, copyErr)
	}

	if closeErr != nil {
		return errors.Join(resultErr, writeFinalizationErrors(ctx, cmd, runErr, closeErr))
	}

	if errors.Is(runErr, clibase.ErrSubcommandRequired) && !clibase.JSONOutputEnabled(ctx, cmd) {
		return resultErr
	}

	if output.streaming && !clibase.JSONOutputEnabled(ctx, cmd) {
		if runErr != nil && !clibase.CommandErrorWasRendered(runErr) {
			return errors.Join(resultErr, writeStreamDiagnosticError(cmd, runErr))
		}

		return resultErr
	}

	return errors.Join(resultErr, clibase.WriteCommandError(ctx, cmd, runErr))
}

func copyStagedBuffers(
	output *commandBuffer, diagnostics *commandBuffer,
	stdout io.Writer, stderr io.Writer,
	runErr error,
) error {
	var outputErr error

	_, hasResult := errors.AsType[*commandResultError](runErr)
	if !output.failed && !output.streaming &&
		(runErr == nil || clibase.CommandErrorWasRendered(runErr) ||
			errors.Is(runErr, clibase.ErrSubcommandRequired) || hasResult) {
		_, outputErr = io.Copy(stdout, bytes.NewReader(output.Bytes()))
	}

	var diagnosticErr error
	if !diagnostics.streaming {
		_, diagnosticErr = io.Copy(stderr, bytes.NewReader(diagnostics.Bytes()))
	}

	if outputErr != nil || diagnosticErr != nil {
		return commandOutputError(errors.Join(outputErr, diagnosticErr))
	}

	return nil
}

func writeStreamDiagnosticError(cmd *cobra.Command, err error) error {
	if err == nil ||
		onlyErrorCauses(
			err,
			context.Canceled,
			clibase.ErrTerminated,
			io.ErrClosedPipe,
			syscall.EPIPE,
		) {
		return nil
	}

	msg := clibase.HumanErrorMessage(err)
	if errors.Is(err, context.Canceled) {
		msg = "log operation failed during cancellation"
	} else if cmd != nil && clibase.ExitCode(err) == exitCodeUsage {
		msg += "; run '" + cmd.CommandPath() + " --help' for valid usage"
	}

	_, writeErr := fmt.Fprintf(cmd.ErrOrStderr(), "%s\n", msg)

	return commandOutputError(writeErr)
}

func writeFinalizationErrors(
	ctx context.Context,
	cmd *cobra.Command,
	runErr error,
	closeErr error,
) error {
	if cause := clibase.UncertainCause(runErr); cause != nil {
		runErr = cause
	}

	if err := clibase.WriteCommandError(ctx, cmd, runErr); err != nil {
		return err
	}

	return clibase.WriteCommandError(ctx, cmd, closeErr)
}

func publishFinalizationFailure(
	ctx context.Context,
	cmd *cobra.Command,
	output *commandBuffer,
	runErr error, closeErr error,
) error {
	combined := errors.Join(runErr, closeErr)

	diagnostic := closeErr
	if cause := clibase.UncertainCause(runErr); cause != nil {
		diagnostic = cause
	}

	var fields map[string]json.RawMessage
	if !output.failed && json.Unmarshal(output.Bytes(), &fields) == nil &&
		fields["result"] != nil &&
		string(fields["result"]) != "null" {
		writeErr := clibase.WriteJSONResultFailure(cmd, fields["result"], diagnostic)

		return NewExitError(exitCodeGeneral, errors.Join(combined, writeErr))
	}

	return NewExitError(
		exitCodeGeneral,
		errors.Join(combined, clibase.WriteCommandError(ctx, cmd, diagnostic)),
	)
}

func openLogSink(cmd *cobra.Command, cfg *config.Config) (logSink, error) {
	logPath, err := config.GetLogFile(cfg)
	if err != nil {
		return nil, oops.In("cli").With("operation", "configure_logging").Wrap(err)
	}

	logPath, err = filepath.Abs(logPath)
	if err != nil {
		return nil, oops.In("cli").With("operation", "configure_logging").Wrap(err)
	}

	policy := logging.RotationPolicy{
		MaxBytes:    cfg.Settings.LogMaxBytes,
		BackupCount: cfg.Settings.LogBackups,
	}

	if cmd.Annotations[clibase.AnnotationBackgroundLog] != "" {
		return logging.OpenBackgroundWithPolicy(logPath, policy), nil
	}

	sink, err := logging.OpenWithPolicy(logPath, policy)
	if err != nil {
		return nil, oops.In("cli").
			Code("logging_failed").
			With("operation", "configure_logging").
			Wrap(fmt.Errorf("%w: %w", clibase.ErrLogFileUnavailable, err))
	}

	return sink, nil
}

func newDeferredLogSink(open func() (logSink, error)) *deferredLogSink {
	sink := &deferredLogSink{
		open:    open,
		sink:    nil,
		openErr: nil,
		closed:  false,
		logger:  zerolog.Logger{},
	}
	sink.level.Store(int32(zerolog.Disabled))
	sink.logger = zerolog.New(sink).
		Level(zerolog.TraceLevel).
		Sample(sink).
		Hook(zerolog.HookFunc(func(event *zerolog.Event, _ zerolog.Level, _ string) {
			event.Str("time", time.Now().UTC().Format(time.RFC3339Nano))
		}))

	return sink
}

func (d *deferredLogSink) Logger() zerolog.Logger {
	return d.logger
}

// SetLevel opens the log file the first time a level other than disabled is set.
func (d *deferredLogSink) SetLevel(level zerolog.Level) {
	d.level.Store(int32(level))

	if level == zerolog.Disabled {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return
	}

	if d.sink == nil {
		sink, err := d.open()
		if err != nil {
			d.openErr = err
			// The command's log is the thing that failed, so stderr is the only place left to say so.
			_, _ = fmt.Fprintf(
				os.Stderr,
				"sesh: log file unavailable after log level reload: %v\n",
				err,
			)

			return
		}

		d.sink = sink
		d.openErr = nil
	}

	d.sink.SetLevel(level)
}

func (d *deferredLogSink) Sample(level zerolog.Level) bool {
	return d.allows(level)
}

func (d *deferredLogSink) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	if !d.allows(level) {
		return len(p), nil
	}

	d.mu.Lock()
	sink := d.sink
	d.mu.Unlock()

	if sink == nil {
		return len(p), nil
	}

	return sink.WriteLevel(level, p)
}

func (d *deferredLogSink) Write(p []byte) (int, error) {
	return d.WriteLevel(zerolog.NoLevel, p)
}

func (d *deferredLogSink) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.closed = true

	if d.sink == nil {
		return d.openErr
	}

	return d.sink.Close()
}

func (d *deferredLogSink) allows(level zerolog.Level) bool {
	//nolint:gosec // G115: the value was stored from a zerolog.Level, so it fits in int8.
	current := zerolog.Level(d.level.Load())

	return current != zerolog.Disabled && level >= current
}
