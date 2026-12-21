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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/cli/actioncli"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/snapshot/restore"
	"github.com/zigai/sesh/internal/snapshot/store"
)

func TestApplicationInformationalCommandsSkipConfiguration(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"--version"}, {snapshotCmd, "--help"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var stdout, stderr bytes.Buffer

			args = append(args, testConfigFlag, filepath.Join(t.TempDir(), "missing.toml"))
			if err := ExecuteApplication(t.Context(), args, nil, &stdout, &stderr); err != nil {
				t.Fatal(err)
			}

			if stdout.Len() == 0 || stderr.Len() != 0 {
				t.Fatalf("unexpected output: %q / %q", stdout.String(), stderr.String())
			}
		})
	}
}

func runtimeConfig(t *testing.T, level string) (string, string) {
	t.Helper()
	base := t.TempDir()
	path, logPath := filepath.Join(base, "config.toml"), filepath.Join(base, "private-log.jsonl")

	data := fmt.Sprintf("[settings]\nlog_level = %q\n[paths]\nlog_file = %q\n", level, logPath)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	return path, logPath
}

func TestUnopenableLogFileNamesTheSettingAndTheDoctor(t *testing.T) {
	t.Parallel()

	base := t.TempDir()

	locked := filepath.Join(base, "locked")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}

	cfg := filepath.Join(base, "config.toml")
	if err := os.WriteFile(
		cfg,
		fmt.Appendf(nil, "[paths]\nlog_file = %q\n", filepath.Join(locked, "state", "sesh.log")),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	err := ExecuteApplication(
		t.Context(),
		[]string{
			snapshotCmd,
			"history",
			testRepositoryFlag,
			filepath.Join(base, "repository"),
			testConfigFlag,
			cfg,
		},
		nil,
		&stdout,
		&stderr,
	)
	if err == nil {
		t.Fatal("a command whose log cannot open must fail")
	}

	want := "log file cannot be opened; set paths.log_file to a file in a writable directory; " +
		"run 'sesh doctor' for details\n"
	if stderr.String() != want {
		t.Fatalf("stderr = %q, want %q", stderr.String(), want)
	}
}

func TestApplicationReadBoundaryLogging(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(
			strconv.FormatBool(missing),
			func(t *testing.T) { testReadBoundaryLogging(t, missing) },
		)
	}
}

func testReadBoundaryLogging(t *testing.T, missing bool) {
	t.Helper()
	cfg, logPath := runtimeConfig(t, "info")

	repoPath := filepath.Join(t.TempDir(), "private-repository-canary")
	if !missing {
		repo, err := store.Open(t.Context(), repoPath)
		if err != nil {
			t.Fatal(err)
		}

		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
	}

	var stdout, stderr bytes.Buffer

	err := ExecuteApplication(
		t.Context(),
		[]string{
			snapshotCmd,
			"history",
			testRepositoryFlag,
			repoPath,
			testConfigFlag,
			cfg,
			testJSONFlag,
		},
		nil,
		&stdout,
		&stderr,
	)
	if (err != nil) != missing {
		t.Fatalf("result: %v", err)
	}

	var env testJSONEnvelope

	if missing {
		if stdout.Len() != 0 {
			t.Fatal("failure wrote stdout")
		}

		env = singleRuntimeEnvelope(t, stderr.Bytes())
	} else {
		if stderr.Len() != 0 {
			t.Fatal("success wrote stderr")
		}

		env = singleRuntimeEnvelope(t, stdout.Bytes())
	}

	if env.OK == missing {
		t.Fatalf("wrong result: %+v", env)
	}

	level, status := "info", "ok"
	if missing {
		level, status = "error", "failed"
	}

	assertRuntimeLog(t, logPath, "cli", "history", level, status)
}

func TestCorruptRepositoryFailureNamesTheStoreStep(t *testing.T) {
	cfg, logPath := runtimeConfig(t, "info")

	repoPath := filepath.Join(t.TempDir(), "private-repository-canary")

	repo, err := store.Open(t.Context(), repoPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(repoPath, "catalog.json"),
		[]byte("{not json"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	args := []string{
		snapshotCmd,
		"list",
		testRepositoryFlag,
		repoPath,
		testConfigFlag,
		cfg,
		testJSONFlag,
	}
	if err := ExecuteApplication(t.Context(), args, nil, &stdout, &stderr); err == nil {
		t.Fatal("listing a corrupt repository must fail")
	}

	assertRuntimeLog(t, logPath, "cli", "list", "error", "failed")

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	var record map[string]any
	if err := json.Unmarshal(
		bytes.Split(bytes.TrimSpace(data), []byte("\n"))[1],
		&record,
	); err != nil {
		t.Fatal(err)
	}

	if record["reason"] != "repositoryCorrupt" || record["store_step"] == nil {
		t.Fatalf(
			"corruption record = %v, want reason repositoryCorrupt with the store step",
			record,
		)
	}

	if errorContext, _ := record["error_context"].(map[string]any); errorContext["repository"] != repoPath ||
		errorContext["file"] != "catalog.json" {
		t.Fatalf(
			"corruption record = %v, want the repository path and catalog file in its error context",
			record,
		)
	}
}

func TestApplicationDisabledLogging(t *testing.T) {
	cfg, logPath := runtimeConfig(t, "disabled")

	var stdout, stderr bytes.Buffer

	_ = ExecuteApplication(
		t.Context(),
		[]string{
			snapshotCmd,
			"history",
			testRepositoryFlag,
			filepath.Join(t.TempDir(), "missing"),
			testConfigFlag,
			cfg,
			testJSONFlag,
		},
		nil,
		&stdout,
		&stderr,
	)
	if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disabled log exists: %v", err)
	}
}

func TestApplicationLogLevelComesFromFlagOrConfig(t *testing.T) {
	tests := []struct {
		name        string
		configLevel string
		flag        []string
		wantLines   int
	}{
		{name: "empty config level means info", configLevel: "", wantLines: 2},
		{
			name:        "flag lowers the configured level",
			configLevel: "error",
			flag:        []string{"--log-level", "info"},
			wantLines:   2,
		},
		{
			name:        "flag raises the configured level",
			configLevel: "info",
			flag:        []string{"--log-level", "ERROR"},
			wantLines:   1,
		},
		{
			name:        "flag disables logging",
			configLevel: "info",
			flag:        []string{"--log-level", "disabled"},
			wantLines:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, logPath := runtimeConfig(t, tt.configLevel)
			args := append([]string{
				snapshotCmd,
				"history",
				testRepositoryFlag,
				filepath.Join(t.TempDir(), "missing"),
				testConfigFlag,
				cfg,
				testJSONFlag,
			}, tt.flag...)

			var stdout, stderr bytes.Buffer

			err := ExecuteApplication(t.Context(), args, nil, &stdout, &stderr)
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected outcome: %v", err)
			}

			data, err := os.ReadFile(logPath)
			if errors.Is(err, os.ErrNotExist) {
				data = nil
			} else if err != nil {
				t.Fatal(err)
			}

			if got := bytes.Count(data, []byte("\n")); got != tt.wantLines {
				t.Fatalf("log records = %d, want %d: %s", got, tt.wantLines, data)
			}
		})
	}
}

func TestApplicationRejectsInvalidLogLevelFlag(t *testing.T) {
	cfg, logPath := runtimeConfig(t, "info")

	var stdout, stderr bytes.Buffer

	err := ExecuteApplication(
		t.Context(),
		[]string{snapshotCmd, "history", "--log-level", "verbose", testConfigFlag, cfg},
		nil,
		&stdout,
		&stderr,
	)
	if ExitCode(err) != exitCodeUsage {
		t.Fatalf("unexpected outcome: %v", err)
	}

	if !strings.Contains(stderr.String(), "invalid --log-level") {
		t.Fatalf("stderr = %q, want the flag named", stderr.String())
	}

	if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("usage touched log: %v", err)
	}
}

func TestReloadedLogLevelReachesTheRunningCommandUnlessTheFlagSetIt(t *testing.T) {
	for _, flagged := range []bool{false, true} {
		t.Run("flag="+strconv.FormatBool(flagged), func(t *testing.T) {
			cfg, logPath := runtimeConfig(t, "info")
			root := newRootCommand()

			cmd, _, err := root.Find([]string{"daemon", "agent-window-status"})
			if err != nil {
				t.Fatal(err)
			}

			cmd.RunE = func(cmd *cobra.Command, _ []string) error {
				if err := clibase.SetLogLevel(cmd.Context(), "debug"); err != nil {
					return err
				}

				zerolog.Ctx(cmd.Context()).Debug().Msg("debug after reload")

				return nil
			}

			args := []string{"daemon", "agent-window-status", testConfigFlag, cfg}
			if flagged {
				args = append(args, "--log-level", "info")
			}

			root.SetArgs(args)

			runtime := commandRuntime{cmd: root}
			root.PersistentPreRunE = runtime.prepare

			_, runErr := root.ExecuteContextC(t.Context())
			if err := errors.Join(runErr, runtime.finish(runErr)); err != nil {
				t.Fatal(err)
			}

			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}

			if got := bytes.Contains(data, []byte("debug after reload")); got == flagged {
				t.Fatalf("debug record written = %t with flag = %t: %s", got, flagged, data)
			}
		})
	}
}

func TestReloadEnablesLoggingThatStartedDisabled(t *testing.T) {
	cfg, logPath := runtimeConfig(t, "disabled")
	root := newRootCommand()

	cmd, _, err := root.Find([]string{"daemon", "agent-window-status"})
	if err != nil {
		t.Fatal(err)
	}

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		logger := zerolog.Ctx(cmd.Context())
		logger.Error().Msg("error while disabled")

		if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("disabled logging touched the log file: %v", err)
		}

		if err := clibase.SetLogLevel(cmd.Context(), "info"); err != nil {
			return err
		}

		logger.Debug().Msg("debug after reload")
		logger.Info().Msg("info after reload")

		return nil
	}

	root.SetArgs([]string{"daemon", "agent-window-status", testConfigFlag, cfg})

	runtime := commandRuntime{cmd: root}
	root.PersistentPreRunE = runtime.prepare

	_, runErr := root.ExecuteContextC(t.Context())
	if err := errors.Join(runErr, runtime.finish(runErr)); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(data, []byte("info after reload")) ||
		bytes.Contains(data, []byte("debug after reload")) ||
		bytes.Contains(data, []byte("error while disabled")) {
		t.Fatalf("log after reload = %s", data)
	}
}

func TestPanicIsLoggedAndFlushedBeforeItContinues(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "sesh.log")
	runtime := commandRuntime{
		cmd:         nil,
		sink:        logging.OpenBackground(logPath),
		operation:   "history",
		output:      nil,
		diagnostics: nil,
		started:     time.Time{},
	}

	var recovered any

	func() {
		defer func() { recovered = recover() }()
		defer runtime.recoverPanic()

		panic("command broke")
	}()

	if recovered != "command broke" {
		t.Fatalf("recovered = %v, want the original panic", recovered)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	var record map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &record); err != nil {
		t.Fatalf("log = %s: %v", data, err)
	}

	if record["reason"] != "panic" || record["panic_type"] != "string" ||
		!strings.Contains(fmt.Sprint(record["stack"]), "recoverPanic") {
		t.Fatalf("panic record = %s", data)
	}

	if bytes.Contains(data, []byte("command broke")) {
		t.Fatalf("panic record leaked the panic payload: %s", data)
	}
}

func TestApplicationNoConfigStillAppliesExplicitEnvironment(t *testing.T) {
	base := t.TempDir()
	logPath := filepath.Join(base, "env-log.jsonl")
	t.Setenv("SESH_PATHS_LOG_FILE", logPath)
	t.Setenv("SESH_SETTINGS_LOG_LEVEL", "error")

	var stdout, stderr bytes.Buffer

	err := ExecuteApplication(
		t.Context(),
		[]string{
			snapshotCmd,
			"history",
			testRepositoryFlag,
			filepath.Join(base, "missing"),
			testConfigFlag,
			filepath.Join(base, "missing.toml"),
			testNoConfigFlag,
			testJSONFlag,
		},
		nil,
		&stdout,
		&stderr,
	)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected outcome: %v", err)
	}

	singleRuntimeEnvelope(t, stderr.Bytes())

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != 1 {
		t.Fatalf("level filtering failed: %s", data)
	}

	assertRuntimeRecord(t, lines[0], "cli", "history", "error", "failed")
}

func TestApplicationUsageFailureDoesNotOpenLog(t *testing.T) {
	cfg, logPath := runtimeConfig(t, "info")

	var stdout, stderr bytes.Buffer

	err := ExecuteApplication(
		t.Context(),
		[]string{snapshotCmd, "save", "--unknown", testConfigFlag, cfg, testJSONFlag},
		nil,
		&stdout,
		&stderr,
	)
	if ExitCode(err) != exitCodeUsage {
		t.Fatalf("unexpected outcome: %v", err)
	}

	singleRuntimeEnvelope(t, stderr.Bytes())

	if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("usage touched log: %v", err)
	}
}

func TestApplicationRejectsEmptyConfigPath(t *testing.T) {
	var stdout, stderr bytes.Buffer

	err := ExecuteApplication(
		t.Context(),
		[]string{snapshotCmd, "history", testConfigFlag, "", testJSONFlag},
		nil,
		&stdout,
		&stderr,
	)
	if ExitCode(err) != exitCodeUsage {
		t.Fatalf("unexpected outcome: %v", err)
	}

	env := singleRuntimeEnvelope(t, stderr.Bytes())
	if env.Error == nil || !strings.Contains(env.Error.Message, "--config requires a file path") {
		t.Fatalf("diagnostic does not reject the empty config path: %s", stderr.Bytes())
	}
}

func TestApplicationUnknownFlagNamesTheFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer

	err := ExecuteApplication(
		t.Context(),
		[]string{snapshotCmd, "history", "--mistyped-flag=value-canary", testJSONFlag},
		nil,
		&stdout,
		&stderr,
	)
	if ExitCode(err) != exitCodeUsage {
		t.Fatalf("unexpected outcome: %v", err)
	}

	env := singleRuntimeEnvelope(t, stderr.Bytes())
	if env.Error == nil || !strings.Contains(env.Error.Message, "unknown flag: --mistyped-flag") ||
		!strings.Contains(env.Error.Message, "snapshot history --help") {
		t.Fatalf("diagnostic does not name the unknown flag: %s", stderr.Bytes())
	}

	if bytes.Contains(stderr.Bytes(), []byte("value-canary")) {
		t.Fatalf("diagnostic echoed the flag value: %s", stderr.Bytes())
	}
}

func TestApplicationConfigurationUsesProvidedInput(t *testing.T) {
	base := t.TempDir()
	logPath := filepath.Join(base, "input-log.jsonl")
	input := strings.NewReader(fmt.Sprintf("[paths]\nlog_file = %q\n", logPath))

	var stdout, stderr bytes.Buffer

	err := ExecuteApplication(
		t.Context(),
		[]string{
			snapshotCmd,
			"history",
			testRepositoryFlag,
			filepath.Join(base, "missing"),
			testConfigFlag,
			"-",
			testJSONFlag,
		},
		input,
		&stdout,
		&stderr,
	)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected outcome: %v", err)
	}

	singleRuntimeEnvelope(t, stderr.Bytes())
	assertRuntimeLog(t, logPath, "cli", "history", "error", "failed")
}

func TestApplicationHumanConfigDiagnostics(t *testing.T) {
	tests := map[string]struct {
		config string
		want   string
	}{
		"validation reason": {
			config: "[display]\nsesh_format = \"{session_name} {custom.weather}\"\n",
			want: "configuration could not be loaded: invalid display.sesh_format: " +
				"undefined custom field: custom.weather has no display.fields.weather entry; " +
				"run 'sesh doctor' for details\n",
		},
		"unknown key": {
			config: "[settings]\nlog_levl = \"debug\"\n",
			want: "invalid configuration at line 2, column 1: unknown key settings.log_levl; " +
				"run 'sesh doctor' for details\n",
		},
		"wrong value type": {
			config: "[theme]\npreset = 5\n",
			want: "invalid configuration at line 2, column 10: wrong value type for theme.preset (got integer); " +
				"run 'sesh doctor' for details\n",
		},
		"duplicate table": {
			config: "[theme]\n[theme]\n",
			want:   "invalid configuration at line 2, column 2: duplicate key theme; run 'sesh doctor' for details\n",
		},
		"syntax": {
			config: "[theme]\npreset = = 1\n",
			want:   "invalid configuration at line 2, column 10: invalid TOML syntax; run 'sesh doctor' for details\n",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer

			err := ExecuteApplication(
				t.Context(),
				[]string{
					"snapshot",
					"history",
					testRepositoryFlag,
					filepath.Join(t.TempDir(), "missing"),
					testConfigFlag,
					"-",
				},
				strings.NewReader(tt.config),
				&stdout,
				&stderr,
			)
			if err == nil {
				t.Fatal("invalid config accepted")
			}

			if got := stderr.String(); got != tt.want {
				t.Fatalf("stderr = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestApplicationConfigDiagnosticsRetainLocationWithoutPrivateValues(t *testing.T) {
	var stdout, stderr bytes.Buffer

	input := strings.NewReader("[settings]\nlog_levl = \"private-canary\"\n")

	err := ExecuteApplication(
		t.Context(),
		[]string{
			snapshotCmd,
			"history",
			testRepositoryFlag,
			filepath.Join(t.TempDir(), "missing"),
			testConfigFlag,
			"-",
			testJSONFlag,
		},
		input,
		&stdout,
		&stderr,
	)
	if err == nil {
		t.Fatal("invalid config accepted")
	}

	env := singleRuntimeEnvelope(t, stderr.Bytes())
	if env.Error == nil || env.Error.Code != "configurationFailed" ||
		!strings.Contains(env.Error.Message, "line 2") {
		t.Fatalf("wrong configuration diagnostic: %s", stderr.Bytes())
	}

	if bytes.Contains(stderr.Bytes(), []byte("private-canary")) {
		t.Fatal("private value echoed")
	}
}

func assertRuntimeLog(
	t *testing.T,
	path string,
	component string,
	operation string,
	level string,
	status string,
) {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("expected start and one outcome: %s", data)
	}

	for i, line := range lines {
		wantLevel, wantStatus := "info", "started"
		if i == 1 {
			wantLevel, wantStatus = level, status
		}

		assertRuntimeRecord(t, line, component, operation, wantLevel, wantStatus)
	}
}

func assertRuntimeRecord(
	t *testing.T,
	line []byte,
	component string,
	operation string,
	level string,
	status string,
) {
	t.Helper()

	var record map[string]any
	if err := json.Unmarshal(line, &record); err != nil {
		t.Fatal(err)
	}

	if record["component"] != component || record["operation"] != operation {
		t.Fatalf("wrong boundary: %s", line)
	}

	if record["level"] != level || record["status"] != status {
		t.Fatalf("wrong event: %s", line)
	}

	assertRuntimeOutcomeContext(t, line, record)
	assertRuntimeLogFields(t, record)
}

func assertRuntimeOutcomeContext(t *testing.T, line []byte, record map[string]any) {
	t.Helper()

	if record["status"] == "started" {
		return
	}

	if record["status"] != "ok" && record["reason"] == nil && record["phase"] == nil &&
		record["code"] == nil {
		t.Fatalf("missing fixed reason: %s", line)
	}

	if record["component"] == "cli" && record["duration_ms"] == nil {
		t.Fatalf("command outcome lacks its duration: %s", line)
	}
}

var runtimePlainLogFields = []string{
	"time",
	"level",
	"component",
	"operation",
	"status",
	"message",
	"reason",
	"phase",
	"code",
	"sessions",
	"windows",
	"panes",
	"error_code",
	"skipped",
	"mismatches",
	"mismatch_reasons",
	"step_reason",
	"pid",
	"version",
	"socket",
	"action",
	"error",
	"error_domain",
	"error_step",
	"generation",
	"attempt",
	"restore_id",
	"restart_panes",
	"resume_panes",
	"carried_resume_panes",
	"unverified_panes",
	"nonrestartable_panes",
	"resumed_panes",
	"restarted_panes",
	"shell_panes",
	"unrecovered_panes",
	"directory_fallback_panes",
}

func assertRuntimeLogFields(t *testing.T, record map[string]any) {
	t.Helper()

	for key, value := range record {
		if !slices.Contains(runtimePlainLogFields, key) &&
			!runtimeTypedLogFieldValid(key, value, record) {
			t.Fatalf("unexpected or invalid log field %s: %#v", key, record)
		}
	}
}

func runtimeTypedLogFieldValid(key string, value any, record map[string]any) bool {
	switch key {
	case "duration_ms":
		duration, ok := value.(float64)
		return ok && duration >= 0
	case "failed_step", "store_step":
		_, ok := value.(string)
		return ok
	case "error_context":
		_, ok := value.(map[string]any)
		return ok
	case "verified":
		_, ok := value.(bool)
		return ok && record["operation"] == "restore" && record["component"] == "snapshot"
	case "terminal_text_omitted", "floating_panes_omitted":
		_, ok := value.(float64)
		return ok && record["operation"] == "save" && record["component"] == "snapshot"
	default:
		return false
	}
}

func singleRuntimeEnvelope(t *testing.T, data []byte) testJSONEnvelope {
	t.Helper()

	decoder := json.NewDecoder(bytes.NewReader(data))

	var env testJSONEnvelope
	if err := decoder.Decode(&env); err != nil {
		t.Fatalf("invalid JSON %q: %v", data, err)
	}

	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		t.Fatalf("extra output %q: %v", data, err)
	}

	return env
}

func TestFinalizationFailurePreservesResultAndUncertainty(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(
			strconv.FormatBool(uncertain),
			func(t *testing.T) { testFinalizationFailure(t, uncertain) },
		)
	}
}

func testFinalizationFailure(t *testing.T, uncertain bool) {
	t.Helper()

	cmd := findTestCommand(t, snapshotCmd, "save")
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatal(err)
	}

	var output, diagnostics commandBuffer

	_, err := output.Write(
		[]byte(
			`{"schemaVersion":1,"ok":true,"result":{"generation":"9007199254740993","sequence":9007199254740993},` +
				`"error":null}`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}

	closeErr := io.ErrClosedPipe

	var runErr error
	if uncertain {
		runErr = clibase.NewRenderedCommandError(store.ErrUncertain)
	}

	var stdout, stderr bytes.Buffer

	err = publishCommandOutput(
		t.Context(),
		cmd,
		&output,
		&diagnostics,
		&stdout,
		&stderr,
		runErr,
		closeErr,
	)
	if !errors.Is(err, closeErr) || (uncertain && !errors.Is(err, store.ErrUncertain)) {
		t.Fatalf("lost cause: %v", err)
	}

	assertFinalizationOutput(t, stdout.Bytes(), stderr.Bytes(), uncertain)
}

func assertFinalizationOutput(t *testing.T, stdout []byte, stderr []byte, uncertain bool) {
	t.Helper()

	env := singleRuntimeEnvelope(t, stdout)
	if env.OK || env.Error == nil || len(stderr) != 0 {
		t.Fatalf("invalid finalization output: %+v / %q", env, stderr)
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(env.Result, &fields); err != nil {
		t.Fatal(err)
	}

	if string(fields["sequence"]) != "9007199254740993" {
		t.Fatalf("result changed: %s", env.Result)
	}

	if uncertain && env.Error.Code != "publicationUncertain" {
		t.Fatalf("wrong uncertainty: %+v", env.Error)
	}
}

func TestCommandBufferBoundsStringWrites(t *testing.T) {
	var output commandBuffer

	_, err := io.WriteString(&output, strings.Repeat("x", maxCommandOutput+1))
	if !errors.Is(err, errCommandOutputLimit) || !output.failed || len(output.Bytes()) != 0 {
		t.Fatalf("limit bypass: %v", err)
	}
}

func TestFinalizationWithoutResultRetainsUncertaintyDiagnostic(t *testing.T) {
	for _, jsonMode := range []bool{false, true} {
		t.Run(strconv.FormatBool(jsonMode), func(t *testing.T) {
			cmd := findTestCommand(t, snapshotCmd, "save")
			if err := cmd.Flags().Set("json", strconv.FormatBool(jsonMode)); err != nil {
				t.Fatal(err)
			}

			var (
				output, diagnostics commandBuffer
				stdout, stderr      bytes.Buffer
			)

			err := publishCommandOutput(t.Context(),
				cmd,
				&output,
				&diagnostics,
				&stdout,
				&stderr,
				clibase.NewRenderedCommandError(store.ErrUncertain),
				io.ErrClosedPipe,
			)
			if !errors.Is(err, store.ErrUncertain) || !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("lost causes: %v", err)
			}

			if stdout.Len() != 0 || !strings.Contains(stderr.String(), "durability uncertain") {
				t.Fatalf("wrong streams: %q / %q", stdout.String(), stderr.String())
			}

			if jsonMode {
				singleRuntimeEnvelope(t, stderr.Bytes())
			}
		})
	}
}

func TestApplicationOutputFailurePreservesCause(t *testing.T) {
	var stderr bytes.Buffer

	err := ExecuteApplication(
		t.Context(),
		[]string{"--version"},
		nil,
		failingRuntimeWriter{},
		&stderr,
	)
	if !errors.Is(err, io.ErrClosedPipe) || stderr.Len() != 0 {
		t.Fatalf("output failure: %v / %q", err, stderr.String())
	}
}

type failingRuntimeWriter struct{}

func TestHumanFinalizationReportsPrimaryAndCleanupFailures(t *testing.T) {
	cmd := findTestCommand(t, snapshotCmd, "save")

	var (
		output, diagnostics commandBuffer
		stdout, stderr      bytes.Buffer
	)

	err := publishCommandOutput(t.Context(),
		cmd,
		&output,
		&diagnostics,
		&stdout,
		&stderr,
		store.ErrRecoveryRequired,
		io.ErrClosedPipe,
	)
	if !errors.Is(err, store.ErrRecoveryRequired) || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("lost cause: %v", err)
	}

	if stderr.String() != "latest save requires explicit recovery\nio: read/write on closed pipe\n" {
		t.Fatalf("missing diagnostic: %q", stderr.String())
	}
}

func (failingRuntimeWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

type shortWriteReviewWriter func([]byte) (int, error)

func (w shortWriteReviewWriter) Write(p []byte) (int, error) { return w(p) }

func TestStreamingBufferDetectsShortWrite(t *testing.T) {
	writer := shortWriteReviewWriter(func([]byte) (int, error) { return 0, nil })

	output := commandBuffer{output: writer, streaming: true}
	if _, err := output.Write([]byte("record\n")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write accepted: %v", err)
	}
}

func TestStagedOutputKeepsTheTerminalFilesForAttach(t *testing.T) {
	stdout, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdout.Close() }()

	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stderr.Close() }()

	cmd := &cobra.Command{Use: "attach"}
	cmd.SetIn(stdout)
	cmd.SetOut(&commandBuffer{output: stdout})
	cmd.SetErr(&commandBuffer{output: stderr})

	streams := actioncli.TerminalStreams(cmd)
	if streams.In != stdout || streams.Out != stdout || streams.Err != stderr {
		t.Fatalf(
			"TerminalStreams() = %v/%v/%v, want %v/%v/%v",
			streams.In, streams.Out, streams.Err, stdout, stdout, stderr,
		)
	}
}

func TestLogStreamDiagnosticsPreserveIndependentFailures(t *testing.T) {
	cmd, _, err := newRootCommand().Find([]string{"logs"})
	if err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	cmd.SetErr(&stderr)

	cause := errors.Join(context.Canceled, io.ErrUnexpectedEOF)
	if err := writeStreamDiagnosticError(cmd, cause); err != nil {
		t.Fatal(err)
	}

	if stderr.Len() == 0 || ExitCode(cause) == 0 || ExitCode(cause) == action.ExitCodeCanceled {
		t.Fatalf("independent failure hidden: %q, exit %d", stderr.String(), ExitCode(cause))
	}
}

func TestRestoreRuntimeLogOwnership(t *testing.T) {
	t.Parallel()

	engineFailure := loggedTestError{error: restore.ErrExecutionUncertain}

	cases := []struct {
		name       string
		err        error
		wantRecord bool
	}{
		{"complete", nil, false},
		{
			"partial",
			clibase.NewRenderedCommandError(loggedTestError{error: app.ErrPartialRestore}),
			false,
		},
		{"engine_failure", clibase.NewCommandResultError(engineFailure), false},
		{"independent_cleanup", errors.Join(engineFailure, errSensitiveRaw), true},
		{"admission_failure", errSensitiveRaw, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "restore.jsonl")

			sink, err := logging.Open(path)
			if err != nil {
				t.Fatal(err)
			}

			cmd, _, findErr := newRootCommand().Find([]string{snapshotCmd, "restore"})
			if findErr != nil {
				t.Fatal(findErr)
			}

			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)

			runtime := commandRuntime{
				cmd:         cmd,
				sink:        sink,
				operation:   "restore",
				output:      nil,
				diagnostics: nil,
			}
			if err := runtime.finish(tc.err); err != nil {
				t.Fatal(err)
			}

			assertRestoreBoundaryRecords(t, path, tc.wantRecord)

			if stdout.Len() != 0 || stderr.Len() != 0 {
				t.Fatal("persistent logging contaminated command streams")
			}
		})
	}
}

func assertRestoreBoundaryRecords(t *testing.T, path string, wantRecord bool) {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if !wantRecord {
		if len(data) != 0 {
			t.Fatalf("duplicated engine outcome: %s", data)
		}

		return
	}

	if bytes.Count(data, []byte("\n")) != 1 {
		t.Fatalf("expected one CLI cleanup/admission failure: %s", data)
	}

	assertRuntimeRecord(t, bytes.TrimSpace(data), "cli", "restore", "error", "failed")

	if !bytes.Contains(data, []byte(`"reason"`)) ||
		!bytes.Contains(data, []byte(errSensitiveRaw.Error())) {
		t.Fatalf("unsafe failure schema: %s", data)
	}
}

func TestRestoreTextReceiptSurvivesStagedFailure(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	output := commandBuffer{
		buffer:    bytes.Buffer{},
		output:    &stdout,
		failed:    false,
		streaming: false,
	}
	diagnostics := commandBuffer{
		buffer:    bytes.Buffer{},
		output:    &stderr,
		failed:    false,
		streaming: false,
	}

	receipt := "Operation: 0123456789abcdef0123456789abcdef\n"
	if _, err := output.Write([]byte(receipt)); err != nil {
		t.Fatal(err)
	}

	err := clibase.NewCommandResultError(restore.ErrExecutionUncertain)
	if err := copyStagedBuffers(&output, &diagnostics, &stdout, &stderr, err); err != nil {
		t.Fatal(err)
	}

	if stdout.String() != receipt || stderr.Len() != 0 {
		t.Fatal("restore receipt was discarded")
	}

	cmd, _, findErr := newRootCommand().Find([]string{snapshotCmd, "restore"})
	if findErr != nil {
		t.Fatal(findErr)
	}

	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	if err := clibase.WriteCommandError(t.Context(), cmd, err); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(stderr.String(), "restore effect outcome uncertain") {
		t.Fatal("text receipt suppressed its diagnostic")
	}
}

func TestRestoreUncertaintySurvivesLogFinalizationFailure(t *testing.T) {
	t.Parallel()

	cmd, _, findErr := newRootCommand().Find([]string{snapshotCmd, "restore"})
	if findErr != nil {
		t.Fatal(findErr)
	}

	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatal(err)
	}

	output := commandBuffer{
		buffer:    bytes.Buffer{},
		output:    &stdout,
		failed:    false,
		streaming: false,
	}
	if _, err := output.Write(
		[]byte(`{"result":{"operationId":"0123456789abcdef0123456789abcdef"}}`),
	); err != nil {
		t.Fatal(err)
	}

	err := publishFinalizationFailure(
		t.Context(),
		cmd,
		&output,
		restore.ErrExecutionUncertain,
		errSensitiveRaw,
	)
	if !errors.Is(err, restore.ErrExecutionUncertain) || !errors.Is(err, errSensitiveRaw) {
		t.Fatal("finalization lost an independent cause")
	}

	envelope := singleRuntimeEnvelope(t, stdout.Bytes())
	if envelope.OK || envelope.Error == nil || envelope.Error.Code != "operationUncertain" ||
		stderr.Len() != 0 {
		t.Fatalf("uncertainty hidden by cleanup failure: %s / %s", stdout.String(), stderr.String())
	}
}

func findTestCommand(t *testing.T, path ...string) *cobra.Command {
	t.Helper()

	cmd, _, err := newRootCommand().Find(path)
	if err != nil {
		t.Fatal(err)
	}

	return cmd
}

func TestCommandHandlerUsesContextEnrichedAfterConstruction(t *testing.T) {
	root := newRootCommand()

	var stdout bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"--no-config", "hooks", "list"})

	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		cmd.SetContext(clibase.ContextWithRawArgs(cmd.Context(), []string{"--json"}))
		return nil
	}
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}

	var output map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &output); err != nil {
		t.Fatalf("handler ignored execution-time JSON context: %v; output=%s", err, stdout.Bytes())
	}

	if output["ok"] != true {
		t.Fatalf("unexpected JSON output: %s", stdout.Bytes())
	}
}

func TestPickPopupStreamingErrorHonorsOutputMode(t *testing.T) {
	t.Run("json envelope on failure", func(t *testing.T) {
		var stdout, stderr bytes.Buffer

		err := ExecuteApplication(
			t.Context(),
			[]string{"--no-config", "pick", "popup", testJSONFlag, "--mode", "bogus"},
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		if err == nil {
			t.Fatal("expected bogus popup mode to fail")
		}

		if ExitCode(err) != exitCodeUsage {
			t.Fatalf("ExitCode = %d, want %d (err=%v)", ExitCode(err), exitCodeUsage, err)
		}

		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}

		envelope := singleRuntimeEnvelope(t, stderr.Bytes())
		if envelope.OK || envelope.Error == nil || envelope.Error.Code != "invalidArgument" {
			t.Fatalf("unexpected envelope: %+v (%s)", envelope, stderr.String())
		}
	})

	t.Run("prose diagnostic without json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer

		err := ExecuteApplication(
			t.Context(),
			[]string{"--no-config", "pick", "popup", "--mode", "bogus"},
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		if err == nil {
			t.Fatal("expected bogus popup mode to fail")
		}

		if ExitCode(err) != exitCodeUsage {
			t.Fatalf("ExitCode = %d, want %d (err=%v)", ExitCode(err), exitCodeUsage, err)
		}

		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}

		if !strings.Contains(stderr.String(), "invalid action parameter value") ||
			strings.HasPrefix(strings.TrimSpace(stderr.String()), "{") {
			t.Fatalf("expected prose diagnostic on stderr, got %q", stderr.String())
		}
	})
}
