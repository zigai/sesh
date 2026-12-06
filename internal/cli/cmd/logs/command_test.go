package logs_test

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zigai/sesh/internal/cli/clibase"
)

const (
	formattedWarningRecord = `{"time":"2026-08-06T15:45:52.328165852Z","level":"warn","command":"doctor",` +
		`"version":"dev",` +
		`"commit":"abc123","pid":42,"component":"doctor","check":"continuum-shutdown-save","status":"warning",` +
		`"reason":"save_failed","message":"doctor check non-ok"}`
	formattedInfoRecord = `{"time":"2026-08-06T15:46:01Z","level":"info","command":"continuum.tick","version":"dev",` +
		`"commit":"abc123","pid":43,"component":"resurrect","operation":"save","status":"ok",` +
		`"duplicate":false,"partial":false,"duration_ms":4983,"message":"resurrect save completed"}`
)

func TestLogsCommandFormatsStructuredRecordsWithoutSelfLogging(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n"+formattedInfoRecord+"\n")

	output, stderr, err := executeLogsCommand(t, path, testLogsCmd, "--utc")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	stored, readErr := os.ReadFile(path)
	if readErr != nil || string(stored) != formattedWarningRecord+"\n"+formattedInfoRecord+"\n" {
		t.Fatalf("viewing changed log contents: %v", readErr)
	}

	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}

	want := "" +
		"2026-08-06 15:45:52 WARN  doctor: doctor check non-ok " +
		"status=warning reason=save_failed check=continuum-shutdown-save\n" +
		"2026-08-06 15:46:01 INFO  resurrect: resurrect save completed " +
		"command=continuum.tick operation=save status=ok duration=5.0s\n"
	if output != want {
		t.Fatalf("logs output =\n%q\nwant:\n%q", output, want)
	}
}

func TestLogsCommandVerboseShowsAllFields(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n"+formattedInfoRecord+"\n")

	output, stderr, err := executeLogsCommand(t, path, testLogsCmd, "--verbose")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}

	for _, want := range []string{
		"command=doctor",
		"duplicate=false",
		"pid=42",
		"version=dev",
		"commit=abc123",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("verbose output missing %q: %s", want, output)
		}
	}
}

func TestLogsCommandJSONWritesRawLogBytes(t *testing.T) {
	raw := formattedWarningRecord + "\nnot-json\n"
	path := writeLogsTestFile(t, raw)

	output, stderr, err := executeLogsCommand(t, path, testLogsCmd, "--json")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if output != raw {
		t.Fatalf("raw logs output = %q, want %q", output, raw)
	}

	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
}

func TestLogsCommandPrettyPrintsIndentedJSON(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n")

	output, stderr, err := executeLogsCommand(t, path, testLogsCmd, "--json", "--pretty")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}

	if !strings.Contains(output, "  \"level\": \"warn\",\n") ||
		!strings.Contains(output, "  \"command\": \"doctor\",\n") {
		t.Fatalf("pretty output not indented:\n%s", output)
	}
}

func TestLogsPathSubcommand(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n")

	output, stderr, err := executeLogsCommand(t, path, testLogsCmd, "path")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}

	if strings.TrimSpace(output) != path {
		t.Fatalf("logs path output = %q, want %q", strings.TrimSpace(output), path)
	}
}

func TestLogsClearSubcommand(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n")
	if err := os.WriteFile(path+".1", []byte("old backup\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Non-TTY without --yes must refuse and preserve files.
	_, stderr, err := executeLogsCommand(t, path, testLogsCmd, "clear")
	if err == nil || clibase.ExitCode(err) != exitCodeUsage {
		t.Fatalf(
			"non-interactive clear without --yes: err=%v stderr=%q, want usage error",
			err,
			stderr,
		)
	}

	data, readErr := os.ReadFile(path)
	if readErr != nil || len(data) == 0 {
		t.Fatalf("refused clear modified active log: err=%v len=%d", readErr, len(data))
	}

	output, stderr, err := executeLogsCommand(t, path, testLogsCmd, "clear", "--yes")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}

	if !strings.Contains(output, "Cleared diagnostic log") {
		t.Fatalf("clear output = %q, want Cleared diagnostic log", output)
	}

	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if len(data) != 0 {
		t.Fatalf("cleared file len = %d, want 0", len(data))
	}

	if _, err := os.Stat(path + ".1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup still exists after clear: %v", err)
	}
}

func TestLogsCommandColorEnvironment(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n")

	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	t.Setenv("NOCOLOR", "")
	t.Setenv("CLICOLOR_FORCE", "1")

	forcedOut, _, err := executeLogsCommand(t, path, testLogsCmd)
	if err != nil {
		t.Fatalf("Execute(CLICOLOR_FORCE=1) error = %v", err)
	}

	if !strings.Contains(forcedOut, "\x1b[") {
		t.Fatalf("output = %q, want ANSI escape codes with CLICOLOR_FORCE=1", forcedOut)
	}

	t.Setenv("NO_COLOR", "1")

	noColorOut, _, err := executeLogsCommand(t, path, testLogsCmd)
	if err != nil {
		t.Fatalf("Execute(NO_COLOR=1) error = %v", err)
	}

	if strings.Contains(noColorOut, "\x1b[") {
		t.Fatalf("output = %q, want no ANSI escape codes with NO_COLOR=1", noColorOut)
	}
}

func TestLogsCommandGrepOptions(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n"+formattedInfoRecord+"\n")

	output, _, err := executeLogsCommand(t, path, testLogsCmd, "--grep", "doctor")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if !strings.Contains(output, "doctor check non-ok") ||
		strings.Contains(output, "resurrect save completed") {
		t.Fatalf("grep output mismatch: %s", output)
	}

	insensitive, _, err := executeLogsCommand(t, path, testLogsCmd, "-g", "DOCTOR", "-i")
	if err != nil {
		t.Fatalf("Execute(-i) error = %v", err)
	}

	if !strings.Contains(insensitive, "doctor check non-ok") {
		t.Fatalf("ignore-case grep missed matching record: %s", insensitive)
	}

	inverted, _, err := executeLogsCommand(t, path, testLogsCmd, "-g", "doctor", "--invert-match")
	if err != nil {
		t.Fatalf("Execute(--invert-match) error = %v", err)
	}

	if strings.Contains(inverted, "doctor check non-ok") ||
		!strings.Contains(inverted, "resurrect save completed") {
		t.Fatalf("invert-match output mismatch: %s", inverted)
	}

	_, stderr, err := executeLogsCommand(t, path, testLogsCmd, "-g", "[unclosed_secret")
	if err == nil || clibase.ExitCode(err) != exitCodeUsage {
		t.Fatalf("bad regex error = %v, want usage error", err)
	}

	if !strings.Contains(stderr, "missing closing ]") {
		t.Fatalf("bad regex stderr missing syntax detail: %q", stderr)
	}

	if strings.Contains(stderr, "unclosed_secret") {
		t.Fatalf("bad regex stderr leaked private pattern: %q", stderr)
	}
}

func TestLogsCommandFieldFilter(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n"+formattedInfoRecord+"\n")

	output, _, err := executeLogsCommand(
		t,
		path,
		testLogsCmd,
		"--field", "operation=save",
		"--field", "pid=43",
	)
	if err != nil {
		t.Fatalf("Execute(--field) error = %v", err)
	}

	if strings.Contains(output, "doctor check non-ok") ||
		!strings.Contains(output, "resurrect save completed") {
		t.Fatalf("field filter output mismatch: %s", output)
	}

	negated, _, err := executeLogsCommand(t, path, testLogsCmd, "--field", "status!=ok")
	if err != nil {
		t.Fatalf("Execute(--field !=) error = %v", err)
	}

	if !strings.Contains(negated, "doctor check non-ok") ||
		strings.Contains(negated, "resurrect save completed") {
		t.Fatalf("negated field filter output mismatch: %s", negated)
	}
}

func TestLogsCommandSinceFilter(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n"+formattedInfoRecord+"\n")

	output, _, err := executeLogsCommand(
		t,
		path,
		testLogsCmd,
		"--utc",
		"-s",
		"2026-08-06 15:46:00",
	)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if strings.Contains(output, "doctor check non-ok") {
		t.Fatalf("output contains record before since: %s", output)
	}

	if !strings.Contains(output, "resurrect save completed") {
		t.Fatalf("output missing record after since: %s", output)
	}
}

func TestLogsCommandRelative(t *testing.T) {
	recentRecord := fmt.Sprintf(
		`{"time":%q,"level":"info","component":"popup","message":"recent event"}`+"\n",
		time.Now().UTC().Format(time.RFC3339Nano),
	)
	path := writeLogsTestFile(t, recentRecord)

	output, _, err := executeLogsCommand(t, path, testLogsCmd, "--relative")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if !strings.Contains(output, "just now") && !strings.Contains(output, "s ago") {
		t.Fatalf("output = %q, want relative time indicator", output)
	}
}

func TestLogsCommandDisplaysRetainedBackupsOldestFirst(t *testing.T) {
	active := strings.Replace(
		formattedInfoRecord,
		`"message":"resurrect save completed"`,
		`"message":"active"`,
		1,
	) + "\n"
	newer := strings.Replace(
		formattedInfoRecord,
		`"message":"resurrect save completed"`,
		`"message":"newer backup"`,
		1,
	) + "\n"
	oldest := strings.Replace(
		formattedInfoRecord,
		`"message":"resurrect save completed"`,
		`"message":"oldest backup"`,
		1,
	) + "\n"

	path := writeLogsTestFile(t, active)
	if err := os.WriteFile(path+".1", []byte(newer), 0o600); err != nil {
		t.Fatalf("WriteFile(.1) error = %v", err)
	}

	if err := os.WriteFile(path+".3", []byte(oldest), 0o600); err != nil {
		t.Fatalf("WriteFile(.3) error = %v", err)
	}

	output, _, err := executeLogsCommand(t, path, testLogsCmd, "--json")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if want := oldest + newer + active; output != want {
		t.Fatalf("retained logs output = %q, want %q", output, want)
	}
}

func TestLogsCommandWatchDisplaysExistingRawRecordsAndStopsOnCancellation(t *testing.T) {
	path := writeLogsTestFile(t, formattedWarningRecord+"\n")

	output, _, err := executeCanceledLogsCommand(t, path, testLogsCmd, "--watch", "--json")
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if output != formattedWarningRecord+"\n" {
		t.Fatalf("watch output = %q", output)
	}
}

func TestFormattedLogsOmitCorruptRecordsAndContinue(t *testing.T) {
	active := strings.Replace(
		formattedInfoRecord,
		`"message":"resurrect save completed"`,
		`"message":"active"`,
		1,
	) + "\n"

	path := writeLogsTestFile(t, active)
	if err := os.WriteFile(
		path+".1",
		[]byte("not-json\n"+formattedWarningRecord+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("WriteFile(.1) error = %v", err)
	}

	output, stderr, err := executeLogsCommand(t, path, testLogsCmd)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if !strings.Contains(output, "resurrect: active") {
		t.Fatalf("logs output = %q, want containing resurrect: active", output)
	}

	if !strings.Contains(stderr, "warning: omitted malformed diagnostic log record 1") ||
		strings.Contains(output, "warning:") {
		t.Fatalf("malformed-record diagnostic streams: stdout=%q stderr=%q", output, stderr)
	}
}

func TestLogsCommandRejectsNegativeLines(t *testing.T) {
	path := writeLogsTestFile(t, formattedInfoRecord+"\n")

	for _, flag := range [][]string{{"-n", "-1"}, {"--lines", "-5"}, {"--tail", "-2"}} {
		args := append([]string{testLogsCmd}, flag...)

		_, _, err := executeLogsCommand(t, path, args...)
		if err == nil {
			t.Fatalf("executeLogsCommand(%v) succeeded, want error", flag)
		}

		if clibase.ExitCode(err) != exitCodeUsage {
			t.Fatalf(
				"executeLogsCommand(%v) exit code = %d, want %d",
				flag,
				clibase.ExitCode(err),
				exitCodeUsage,
			)
		}
	}
}

func TestLogsCommandFlagIncompatibilities(t *testing.T) {
	path := writeLogsTestFile(t, formattedInfoRecord+"\n")

	incompatibleCases := [][]string{
		{testLogsCmd, "--all", "--lines", "10"},
		{testLogsCmd, "--watch", "--until", "1h"},
		{testLogsCmd, "--ignore-case"},
		{testLogsCmd, "--invert-match"},
		{testLogsCmd, "--relative", "--utc"},
		{testLogsCmd, "--pretty"},
		{testLogsCmd, "--json", "--verbose"},
		{testLogsCmd, "--json", "--relative"},
		{testLogsCmd, "--json", "--pretty", "--no-wrap"},
		{testLogsCmd, "--component", ""},
		{testLogsCmd, "--component", "cli,"},
		{testLogsCmd, "--exclude-component", ""},
		{testLogsCmd, "--field", "missing_equals"},
		{testLogsCmd, "--field", "=val"},
		{testLogsCmd, "--field", "!=val"},
		{testLogsCmd, "--since", "invalid_time"},
		{testLogsCmd, "--until", "invalid_time"},
		{testLogsCmd, "--since", "-10m"},
		{testLogsCmd, "--since", "1h", "--until", "2h"},
		{testLogsCmd, "unknown-subcommand"},
	}

	for _, tc := range incompatibleCases {
		t.Run(strings.Join(tc, " "), func(t *testing.T) {
			_, stderr, err := executeLogsCommand(t, path, tc...)
			if err == nil {
				t.Fatalf("expected error for incompatible flags %v", tc)
			}

			if clibase.ExitCode(err) != exitCodeUsage {
				t.Fatalf("exit code = %d, want %d (usage)", clibase.ExitCode(err), exitCodeUsage)
			}

			for _, privateArg := range []string{"invalid_time", "-10m", "missing_equals"} {
				if strings.Contains(stderr, privateArg) {
					t.Fatalf("stderr leaked private argument %q: %s", privateArg, stderr)
				}
			}
		})
	}
}

func TestLogsCommandJSONEnvelopesForPathAndClear(t *testing.T) {
	path := writeLogsTestFile(t, formattedInfoRecord+"\n")

	testLogsPathJSONEnvelope(t, path)
	testLogsClearJSONEnvelope(t, path)
}

func testLogsPathJSONEnvelope(t *testing.T, path string) {
	t.Helper()

	out, stderr, err := executeLogsCommand(t, path, testLogsCmd, "path", "--json")
	if err != nil {
		t.Fatalf("execute logs path --json error = %v", err)
	}

	if stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}

	if !strings.Contains(out, `"schemaVersion": 2`) ||
		!strings.Contains(out, `"command": "logs.path"`) ||
		!strings.Contains(out, `"ok": true`) ||
		!strings.Contains(out, path) {
		t.Fatalf("unexpected envelope for logs path: %s", out)
	}
}

func testLogsClearJSONEnvelope(t *testing.T, path string) {
	t.Helper()

	// JSON mode without --yes must fail with usage error.
	_, _, err := executeLogsCommand(t, path, testLogsCmd, "clear", "--json")
	if err == nil || clibase.ExitCode(err) != exitCodeUsage {
		t.Fatalf("logs clear --json without --yes: err=%v, want usage error", err)
	}

	out, stderr, err := executeLogsCommand(t, path, testLogsCmd, "clear", "--yes", "--json")
	if err != nil {
		t.Fatalf("execute logs clear --yes --json error = %v", err)
	}

	if stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}

	if !strings.Contains(out, `"schemaVersion": 2`) ||
		!strings.Contains(out, `"command": "logs.clear"`) ||
		!strings.Contains(out, `"cleared": true`) ||
		!strings.Contains(out, path) {
		t.Fatalf("unexpected envelope for logs clear: %s", out)
	}
}
