package clibase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/samber/oops"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/automation"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/errorstep"
	"github.com/zigai/sesh/internal/git"
	"github.com/zigai/sesh/internal/integration/process"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/remote"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/snapshot/capture"
	"github.com/zigai/sesh/internal/snapshot/engine"
	"github.com/zigai/sesh/internal/snapshot/model"
	"github.com/zigai/sesh/internal/snapshot/restore"
	"github.com/zigai/sesh/internal/snapshot/store"
	"github.com/zigai/sesh/internal/work"
)

const (
	JSONFlagName      = "json"
	JSONSchemaVersion = 2
)

var (
	uncertainErrors = []commandErrorContract{
		{store.ErrUncertain, "publicationUncertain", "snapshot publication durability uncertain"},
		{restore.ErrExecutionUncertain, "operationUncertain", "restore effect outcome uncertain"},
		{
			restore.ErrPriorUncertainty,
			"priorEffectUncertain",
			"previous attempt left an uncertain effect; explicit reconciliation required",
		},
		{
			work.ErrUncertain,
			"workStatePublicationUncertain",
			"work state may have been updated on disk; inspect before retrying",
		},
	}

	workflowErrors = []commandErrorContract{
		{ErrDoctorChecksFailed, "doctorChecksFailed", "doctor checks failed"},
		{
			ErrLogFileUnavailable,
			"logFileUnavailable",
			"log file cannot be opened; set paths.log_file to a file in a writable directory",
		},
		{ErrHelpShorthand, "usageError", "-h is not a help flag; use --help"},
		{ErrConfigPathEmpty, "usageError", "--config requires a file path"},
		{
			engine.ErrRetentionBudgetUnmet,
			"retentionBudgetUnmet",
			"protected snapshot bytes exceed retention budget",
		},
		{
			engine.ErrCollectionQuarantined,
			"collectionQuarantined",
			"snapshot collection preserved contradictory evidence",
		},
		{
			gotmux.ErrOutputLimit,
			"outputLimitExceeded",
			"tmux command output exceeded its byte limit",
		},
		{
			config.ErrConfigExists,
			"configExists",
			"configuration already exists; use --force to replace it",
		},
		{
			config.ErrConfigSymlink,
			"configSymlink",
			"configuration target must not be a symbolic link",
		},
		{
			config.ErrConfigNotRegular,
			"configNotRegularFile",
			"configuration target must be a regular file",
		},
		{
			config.ErrConfigNotDirectory,
			"configNotDirectory",
			"configuration path component is not a directory",
		},
		{app.ErrPartialSnapshot, "partialSnapshot", "parity-incomplete save"},
		{
			app.ErrPartialRestore,
			"partialRestore",
			"restore incomplete: sessions were skipped or not verified; see the summary",
		},
		{remote.ErrActionFailed, "remoteActionFailed", "remote action failed"},
		{
			restore.ErrPriorConflict,
			"priorEffectConflicted",
			"previous restore effects conflict with recorded state; explicit reconciliation required",
		},
		{restore.ErrJournalRequired, "journalUnavailable", "restore journal unavailable"},
		{restore.ErrJournalIncomplete, "journalUnavailable", "restore journal unavailable"},
		{session.ErrNotInsideTmux, "notInsideTmux", "switch requires an attached tmux client"},
		{
			session.ErrInvokingClientUnavailable,
			"clientUnavailable",
			"no attached client displays the invoking session",
		},
		{
			session.ErrInvokingClientAmbiguous,
			"clientAmbiguous",
			"multiple attached clients display the invoking session",
		},
		{session.ErrSwitchUnverified, "switchUnverified", "client switch could not be verified"},
		{
			session.ErrTerminalRequired,
			"interactiveTerminalRequired",
			"attach requires an interactive terminal",
		},
		{session.ErrSessionNotFound, "notFound", "session not found"},
		{session.ErrSessionAlreadyExists, "sessionAlreadyExists", "session already exists"},
		{session.ErrSessionAttached, "sessionAttached", "session is attached"},
		{
			session.ErrSessionReplaced,
			"sessionReplaced",
			"session changed before the operation could finish",
		},
		{
			session.ErrSavedGenerationsProtected,
			"savedGenerationsProtected",
			"saved generations containing the session are protected",
		},
		{
			session.ErrSavedSessionScopeConflict,
			"savedSessionScopeConflict",
			"saved session source endpoint is unverified",
		},
		{agents.ErrRegistrySchema, "agentRegistrySchema", "agent registry schema is not supported"},
		{agents.ErrRegistryCorrupt, "agentRegistryCorrupt", "agent registry is corrupt"},
		{
			agents.ErrRegistryUnavailable,
			"agentRegistryUnavailable",
			"agent registry is unavailable",
		},
		{
			agents.ErrRegistryTooLarge,
			"agentRegistryTooLarge",
			"agent registry exceeds its size limit",
		},
		{
			agents.ErrStyleOwnershipCorrupt,
			"agentStyleOwnershipCorrupt",
			"agent style ownership record is corrupt",
		},
		{
			agents.ErrCurrentContextUnknown,
			"agentContextUnknown",
			"current tmux context could not be determined; pass --pane, --client, or --client-session",
		},
		{agents.ErrCurrentPaneNotLive, "agentPaneNotLive", "agent pane is not a live tmux pane"},
		{agents.ErrPaneNotLive, "agentPaneNotLive", "agent pane is not a live tmux pane"},
		{agents.ErrNoTargetPane, "agentPaneNotFound", "no agent pane needs attention"},
		{agents.ErrEmptyNavigationHistory, "agentHistoryEmpty", "no agent navigation history"},
	}
)

type JSONEnvelope struct {
	SchemaVersion int               `json:"schemaVersion"`
	Command       string            `json:"command"`
	OK            bool              `json:"ok"`
	Result        any               `json:"result"`
	Error         *JSONErrorPayload `json:"error"`
}

type JSONErrorPayload struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	ExitCode int    `json:"exitCode"`
}

type RenderedCommandError struct {
	err error
}

type commandErrorContract struct {
	cause   error
	code    string
	message string
}

type noopValue struct{}

func NewRenderedCommandError(err error) error {
	if err == nil {
		return nil
	}

	return &RenderedCommandError{err: err}
}

func AddJSONFlag(cmd *cobra.Command) {
	if cmd.Flags().Lookup(JSONFlagName) == nil {
		cmd.Flags().Bool(JSONFlagName, false, "Print machine-readable JSON")
	}
}

func CommandErrorWasRendered(err error) bool {
	_, ok := errors.AsType[*RenderedCommandError](err)

	return ok
}

func JSONCommandName(cmd *cobra.Command) string {
	if cmd == nil {
		return "unknown"
	}

	if cmd == cmd.Root() {
		if flag := cmd.Flags().Lookup("version"); flag != nil {
			if showVersion, _ := cmd.Flags().GetBool("version"); showVersion {
				return "version"
			}
		}
	}

	parts := strings.Fields(cmd.CommandPath())
	if len(parts) > 1 {
		parts = parts[1:]
	}

	if len(parts) == 0 {
		return cmd.Name()
	}

	return strings.Join(parts, ".")
}

func JSONErrorCode(err error) string {
	if classified, ok := errors.AsType[*action.Error](
		err,
	); ok &&
		classified.Code != action.CodeFailed {
		return string(classified.Code)
	}

	if contract, ok := matchErrorContract(err, uncertainErrors); ok {
		return contract.code
	}

	if code, ok := storeErrorCode(err); ok {
		return code
	}

	if _, ok := errors.AsType[*ConfigurationError](err); ok {
		return "configurationFailed"
	}

	if _, ok := errors.AsType[*toml.StrictMissingError](err); ok {
		return "configurationFailed"
	}

	if _, ok := errors.AsType[*toml.DecodeError](err); ok {
		return "configurationFailed"
	}

	if code, ok := captureErrorCode(err); ok {
		return code
	}

	if code, ok := sessionErrorCode(err); ok {
		return code
	}

	if contract, ok := matchErrorContract(err, workflowErrors); ok {
		return contract.code
	}

	if errors.Is(err, automation.ErrActiveRestores) {
		return "activeRestores"
	}

	return generalErrorCode(err)
}

func JSONOutputEnabled(ctx context.Context, cmd *cobra.Command) bool {
	if cmd == nil || cmd.Flags().Lookup(JSONFlagName) == nil {
		return false
	}

	enabled, err := cmd.Flags().GetBool(JSONFlagName)
	if err == nil && enabled {
		return true
	}

	if ctx != nil {
		if rawArgs, ok := RawArgsFromContext(ctx); ok && len(rawArgs) > 0 {
			return ProbeJSONFlag(cmd.Flags(), rawArgs)
		}
	}

	return false
}

func NewJSONErrorPayload(err error) *JSONErrorPayload {
	return &JSONErrorPayload{
		Code:     JSONErrorCode(err),
		Message:  SafeCommandErrorMessage(err),
		ExitCode: ExitCode(err),
	}
}

func ProbeJSONFlag(cmdFlags *pflag.FlagSet, args []string) bool {
	fs := pflag.NewFlagSet("probe", pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.ParseErrorsAllowlist.UnknownFlags = true

	var jsonVal bool

	cmdFlags.VisitAll(func(f *pflag.Flag) {
		if f.Name == JSONFlagName {
			fs.BoolVar(&jsonVal, JSONFlagName, false, "")

			return
		}

		fs.AddFlag(&pflag.Flag{
			Name:        f.Name,
			Shorthand:   f.Shorthand,
			Value:       noopValue{},
			DefValue:    f.DefValue,
			NoOptDefVal: f.NoOptDefVal,
		})
	})

	_ = fs.Parse(args)

	return jsonVal
}

func SafeCommandErrorMessage(err error) string {
	if err == nil {
		return ""
	}

	if msg, ok := sentinelErrorMessage(err); ok {
		return msg
	}

	if exitErr, ok := errors.AsType[*ExitError](err); ok && exitErr.safe {
		return exitErr.err.Error()
	}

	return cobraErrorMessage(err)
}

func WriteCommandError(ctx context.Context, cmd *cobra.Command, err error) error {
	if err == nil || CommandErrorWasRendered(err) {
		return nil
	}

	if JSONOutputEnabled(ctx, cmd) {
		var stderr io.Writer = os.Stderr
		if cmd != nil {
			stderr = cmd.ErrOrStderr()
		}

		payload := NewJSONErrorPayload(err)
		payload.Message = commandErrorMessage(cmd, err)

		return writeJSONEnvelope(stderr, JSONEnvelope{
			SchemaVersion: JSONSchemaVersion,
			Command:       JSONCommandName(cmd),
			OK:            false,
			Result:        nil,
			Error:         payload,
		})
	}

	if OnlyErrorCauses(err, context.Canceled, ErrTerminated) {
		return nil
	}

	var stderr io.Writer = os.Stderr
	if cmd != nil {
		stderr = cmd.ErrOrStderr()
	}

	if _, writeErr := fmt.Fprintln(stderr, humanCommandErrorMessage(cmd, err)); writeErr != nil {
		return oops.In("cli").
			With("operation", "write_command_error").
			Wrapf(writeErr, "writing command error")
	}

	return nil
}

func UncertainCause(err error) error {
	contract, _ := matchErrorContract(err, uncertainErrors)

	return contract.cause
}

func HumanErrorMessage(err error) string {
	if msg, ok := HumanConfigurationErrorMessage(err); ok {
		return msg
	}

	if msg, ok := sentinelErrorMessage(err); ok {
		return msg
	}

	if gitErr, ok := errors.AsType[*git.CommandError](err); ok && gitErr.Detail != "" {
		return fmt.Sprintf("git %s failed: %s", gitErr.Subcommand, gitErr.Detail)
	}

	if msg := strings.TrimSpace(err.Error()); msg != "" {
		return msg
	}

	return "operation failed"
}

func NotExistMessage(err error) string {
	if step, ok := errorstep.Owned(err, "snapshot.store"); ok {
		switch step.Operation {
		case "open_generations",
			"open_generation",
			"read_manifest",
			"open_artifacts",
			"open_artifact":
			return "snapshot generation files are missing"
		default:
			return "repository does not exist"
		}
	}

	return "file or directory does not exist"
}

func EnvironmentError(err error) bool {
	if _, ok := errors.AsType[*ConfigurationError](err); ok {
		return true
	}

	if _, ok := errors.AsType[*gotmux.UnsupportedError](err); ok {
		return true
	}

	return errors.Is(err, ErrLogFileUnavailable) || errors.Is(err, exec.ErrNotFound)
}

func HumanConfigurationErrorMessage(err error) (string, bool) {
	cfgErr, ok := errors.AsType[*ConfigurationError](err)
	if !ok {
		return "", false
	}

	message := configurationErrorMessage(cfgErr.err)
	if tomlDocumentError(cfgErr.err) {
		return message, true
	}

	if detail := strings.TrimSpace(cfgErr.Error()); detail != "" {
		message += ": " + detail
	}

	return message, true
}

func WriteJSONResult(cmd *cobra.Command, result any) error {
	return writeJSONEnvelope(cmd.OutOrStdout(), JSONEnvelope{
		SchemaVersion: JSONSchemaVersion,
		Command:       JSONCommandName(cmd),
		OK:            true,
		Result:        result,
		Error:         nil,
	})
}

func WriteJSONResultError(cmd *cobra.Command, result any, err error) error {
	if err == nil {
		return WriteJSONResult(cmd, result)
	}

	writeErr := WriteJSONResultFailure(cmd, result, err)
	if writeErr != nil {
		return errors.Join(err, writeErr)
	}

	return &RenderedCommandError{err: err}
}

func WriteJSONResultFailure(cmd *cobra.Command, result any, err error) error {
	return writeJSONEnvelope(cmd.OutOrStdout(), JSONEnvelope{
		SchemaVersion: JSONSchemaVersion,
		Command:       JSONCommandName(cmd),
		OK:            false,
		Result:        result,
		Error:         NewJSONErrorPayload(err),
	})
}

func (e *RenderedCommandError) Error() string {
	return e.err.Error()
}

func (e *RenderedCommandError) Unwrap() error {
	return e.err
}

func (e *RenderedCommandError) RenderedCommandError() bool {
	return true
}

func (noopValue) String() string { return "" }

func (noopValue) Set(string) error { return nil }

func (noopValue) Type() string { return "string" }

func tomlDocumentError(err error) bool {
	_, strict := errors.AsType[*toml.StrictMissingError](err)
	_, decode := errors.AsType[*toml.DecodeError](err)

	return strict || decode
}

func appendUsageHint(message string, cmd *cobra.Command, err error) string {
	if cmd == nil || ExitCode(err) != ExitCodeUsage {
		return message
	}

	if strings.Contains(message, "\nDid you mean this?\n") {
		return message + "\n\nRun '" + cmd.CommandPath() + " --help' for valid usage."
	}

	return message + "; run '" + cmd.CommandPath() + " --help' for valid usage"
}

func humanCommandErrorMessage(cmd *cobra.Command, err error) string {
	message := HumanErrorMessage(err)
	if EnvironmentError(err) {
		return message + "; run 'sesh doctor' for details"
	}

	return appendUsageHint(message, cmd, err)
}

func commandErrorMessage(cmd *cobra.Command, err error) string {
	return appendUsageHint(SafeCommandErrorMessage(err), cmd, err)
}

func captureErrorCode(err error) (string, bool) {
	switch {
	case errors.Is(err, capture.ErrChanged):
		return "captureChanged", true
	case errors.Is(err, capture.ErrSelection):
		return "selectionRequired", true
	case errors.Is(err, capture.ErrUnsupported) || errors.Is(err, process.ErrUnsupported):
		return "captureUnsupported", true
	case errors.Is(err, tmuxserver.ErrEndpoint):
		return "endpointRequired", true
	case errors.Is(err, capture.ErrProcessDeleted):
		return "captureFailed", true
	case errors.Is(err, engine.ErrLeaseRootRequired):
		return "leaseRootRequired", true
	case errors.Is(err, engine.ErrRepositoryRequired):
		return "repositoryRequired", true
	case errors.Is(err, model.ErrVersion):
		return "snapshotVersionUnsupported", true
	case errors.Is(err, model.ErrInvalid):
		return "snapshotInvalid", true
	default:
		return "", false
	}
}

func captureSentinelMessage(err error) (string, bool) {
	switch {
	case errors.Is(err, capture.ErrChanged):
		return "tmux state changed during observation", true
	case errors.Is(err, capture.ErrSelection):
		return "explicit session selection required", true
	case errors.Is(err, capture.ErrUnsupported) || errors.Is(err, process.ErrUnsupported):
		return "state cannot be represented faithfully by published API", true
	case errors.Is(err, tmuxserver.ErrEndpoint):
		return "an explicit absolute tmux socket is required", true
	case errors.Is(err, capture.ErrProcessDeleted):
		return "process executable or working directory was deleted", true
	case errors.Is(err, engine.ErrLeaseRootRequired):
		return "explicit shared lease root required", true
	case errors.Is(err, engine.ErrRepositoryRequired):
		return "repository required", true
	case errors.Is(err, model.ErrVersion):
		return "unsupported snapshot schema version", true
	case errors.Is(err, model.ErrInvalid):
		return "invalid snapshot structure", true
	default:
		return "", false
	}
}

func cobraErrorMessage(err error) string {
	msg := err.Error()

	// pflag and cobra name only the mistyped flag or command, never a flag value.
	for _, prefix := range []string{
		"unknown flag: ",
		"unknown shorthand flag: ",
		"flag needs an argument: ",
		"unknown command ",
	} {
		if strings.HasPrefix(msg, prefix) {
			line, _, _ := strings.Cut(msg, "\n")

			return line
		}
	}

	if strings.Contains(msg, "invalid log level: expected trace, debug, info, warn, or error") {
		return "invalid log level; choose trace, debug, info, warn, or error"
	}

	if ExitCode(err) == ExitCodeUsage {
		return "invalid command usage"
	}

	return "operation failed"
}

func configurationErrorMessage(err error) string {
	docErr, ok := config.AsDocumentError(err)
	if !ok {
		return "configuration could not be loaded"
	}

	return fmt.Sprintf(
		"invalid configuration at line %d, column %d: %s",
		docErr.Line,
		docErr.Column,
		documentProblem(docErr),
	)
}

func documentProblem(docErr config.DocumentError) string {
	problem, keyJoin := "invalid value", " for "

	switch docErr.Reason {
	case config.DocumentErrorReasonUnknownKey:
		problem, keyJoin = "unknown key", " "
	case config.DocumentErrorReasonDuplicateKey:
		problem, keyJoin = "duplicate key", " "
	case config.DocumentErrorReasonInvalidType:
		problem = "wrong value type"
	case config.DocumentErrorReasonDecodeError:
		if docErr.Key == "" {
			return "invalid TOML syntax"
		}
	}

	if docErr.Key != "" {
		problem += keyJoin + docErr.Key
	}

	if docErr.GotType != "" {
		problem += " (got " + docErr.GotType + ")"
	}

	return problem
}

func generalErrorCode(err error) string {
	switch {
	case errors.Is(err, gotmux.ErrNoServer), errors.Is(err, engine.ErrNoServerRunning):
		return "tmuxServerUnavailable"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, os.ErrNotExist):
		return "notFound"
	case errors.Is(err, os.ErrPermission):
		return "permissionDenied"
	case errors.Is(err, ErrUnknownCommand):
		return "unknownCommand"
	case ExitCode(err) == ExitCodeUsage:
		return "usageError"
	default:
		return "operationFailed"
	}
}

func generalSentinelMessage(err error) (string, bool) {
	switch {
	case errors.Is(err, gotmux.ErrNoServer), errors.Is(err, engine.ErrNoServerRunning):
		return "no tmux server is running on the selected socket; start tmux or pass --socket", true
	case errors.Is(err, ErrRepositoryRequired):
		return "--repository is required", true
	case errors.Is(err, ErrSocketRequired):
		return "--socket is required", true
	case errors.Is(err, ErrLeaseRootRequired):
		return "--lease-root is required", true
	case errors.Is(err, context.DeadlineExceeded):
		return "operation timed out", true
	case errors.Is(err, context.Canceled):
		return "operation canceled", true
	case errors.Is(err, os.ErrNotExist):
		return NotExistMessage(err), true
	case errors.Is(err, os.ErrPermission):
		return "permission denied", true
	case errors.Is(err, ErrUnknownCommand):
		return "unknown command", true
	case errors.Is(err, ErrSubcommandRequired):
		return "subcommand required", true
	default:
		return "", false
	}
}

func matchErrorContract(err error, contracts []commandErrorContract) (commandErrorContract, bool) {
	for _, contract := range contracts {
		if errors.Is(err, contract.cause) {
			return contract, true
		}
	}

	return commandErrorContract{cause: nil, code: "", message: ""}, false
}

func sessionErrorCode(err error) (string, bool) {
	if _, ok := errors.AsType[*capture.SessionNotFoundError](err); ok {
		return "sessionNotFound", true
	}

	switch {
	case errors.Is(err, session.ErrCurrentSessionAmbiguous):
		return "currentSessionAmbiguous", true
	case errors.Is(err, session.ErrCatalogLimitExceeded),
		errors.Is(err, session.ErrPaneHistoryLimitExceeded):
		return "catalogLimitExceeded", true
	case errors.Is(err, session.ErrServerIdentityChanged):
		return "serverChanged", true
	case errors.Is(err, session.ErrInvalidIdentity):
		return "invalidIdentity", true
	default:
		return "", false
	}
}

func sessionSentinelMessage(err error) (string, bool) {
	if notFound, ok := errors.AsType[*capture.SessionNotFoundError](err); ok {
		return notFound.Error(), true
	}

	switch {
	case errors.Is(err, session.ErrCurrentSessionAmbiguous):
		return "current pane belongs to multiple sessions", true
	case errors.Is(err, session.ErrCatalogLimitExceeded),
		errors.Is(err, session.ErrPaneHistoryLimitExceeded):
		return "inventory limit exceeded", true
	case errors.Is(err, session.ErrServerIdentityChanged):
		return "tmux server identity changed during observation", true
	case errors.Is(err, session.ErrInvalidIdentity):
		return "invalid session identity", true
	default:
		return "", false
	}
}

func storeErrorCode(err error) (string, bool) {
	switch {
	case errors.Is(err, store.ErrUncertain):
		return "publicationUncertain", true
	case errors.Is(err, store.ErrRecoveryRequired):
		return "recoveryRequired", true
	case errors.Is(err, store.ErrCorrupt):
		return "repositoryCorrupt", true
	case errors.Is(err, store.ErrUnavailable):
		return "snapshotUnavailable", true
	case errors.Is(err, store.ErrConflict):
		return "repositoryConflict", true
	default:
		return "", false
	}
}

func storeSentinelMessage(err error) (string, bool) {
	switch {
	case errors.Is(err, store.ErrUncertain):
		return "snapshot publication durability uncertain", true
	case errors.Is(err, store.ErrRecoveryRequired):
		return "latest save requires explicit recovery", true
	case errors.Is(err, store.ErrCorrupt):
		return corruptRepositoryMessage(err), true
	case errors.Is(err, store.ErrUnavailable):
		return "snapshot generation unavailable", true
	case errors.Is(err, store.ErrConflict):
		return "repository operation conflict", true
	default:
		return "", false
	}
}

func corruptRepositoryMessage(err error) string {
	step, _ := errorstep.Owned(err, "snapshot.store")

	switch step.Operation {
	case "decode_catalog":
		return "snapshot catalog is corrupt"
	case "decode_current_state":
		return "snapshot current state is corrupt"
	case "read_generation", "decode_manifest":
		return "snapshot generation is corrupt"
	default:
		return "invalid native repository"
	}
}

func writeJSONEnvelope(output io.Writer, envelope JSONEnvelope) error {
	encoder := json.NewEncoder(output)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")

	if err := encoder.Encode(envelope); err != nil {
		return oops.In("cli").
			With("operation", "write_json").
			Wrapf(err, "encoding JSON command output")
	}

	return nil
}

func sentinelErrorMessage(err error) (string, bool) {
	if peerErr, ok := errors.AsType[*remote.PeerError](err); ok {
		return peerErr.Error(), true
	}

	if contract, ok := matchErrorContract(err, uncertainErrors); ok {
		return contract.message, true
	}

	if msg, ok := storeSentinelMessage(err); ok {
		return msg, true
	}

	if cfgErr, ok := errors.AsType[*ConfigurationError](err); ok {
		return configurationErrorMessage(cfgErr.err), true
	}

	if strictErr, ok := errors.AsType[*toml.StrictMissingError](err); ok {
		return configurationErrorMessage(strictErr), true
	}

	if decodeErr, ok := errors.AsType[*toml.DecodeError](err); ok {
		return configurationErrorMessage(decodeErr), true
	}

	if msg, ok := captureSentinelMessage(err); ok {
		return msg, true
	}

	if msg, ok := sessionSentinelMessage(err); ok {
		return msg, true
	}

	if contract, ok := matchErrorContract(err, workflowErrors); ok {
		return contract.message, true
	}

	return generalSentinelMessage(err)
}
