package daemon_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/testsupport/clitest"
)

const (
	testSocketFlag          = "--socket"
	socketRequiredErrorText = "--socket must be an explicit absolute path"
)

func requireSocketUsageError(t *testing.T, err error) {
	t.Helper()

	if err == nil || clibase.ExitCode(err) != clibase.ExitCodeUsage ||
		!strings.Contains(err.Error(), socketRequiredErrorText) {
		t.Fatalf("error = %v, want the explicit socket usage error", err)
	}
}

func TestDaemonTmuxRequiresExplicitSocket(t *testing.T) {
	t.Parallel()

	for _, socket := range []string{"relative.sock", "/tmp/../tmp/unclean.sock"} {
		exec := clitest.Execute(t, "daemon", "tmux", testSocketFlag, socket, "--no-config")
		requireSocketUsageError(t, exec.Err)
	}
}

func TestDaemonCoordinatorRequiresExplicitSocketBeforeOpeningLogind(t *testing.T) {
	t.Parallel()

	exec := clitest.Execute(t,
		"daemon", "coordinator",
		testSocketFlag, "relative.sock",
		"--history", filepath.Join(t.TempDir(), "history.json"),
		"--no-config",
	)
	if exec.Err == nil || clibase.ExitCode(exec.Err) != clibase.ExitCodeUsage ||
		errors.Is(exec.Err, clibase.ErrUnknownCommand) {
		t.Fatalf("daemon coordinator error = %v, want socket usage error", exec.Err)
	}
}

func TestWaitReadyRejectsANonPositiveTimeout(t *testing.T) {
	t.Parallel()

	for _, timeout := range []string{"0", "-1s"} {
		exec := clitest.Execute(t,
			"daemon", "wait-ready", testSocketFlag, filepath.Join(t.TempDir(), "tmux.sock"),
			"--timeout", timeout,
			"--no-config",
		)
		if exec.Err == nil || clibase.ExitCode(exec.Err) != clibase.ExitCodeUsage ||
			!strings.Contains(exec.Err.Error(), "--timeout must be greater than zero") {
			t.Fatalf("timeout %s error = %v, want the timeout usage error", timeout, exec.Err)
		}
	}
}

func TestTmuxWaitReadyRequiresExplicitSocket(t *testing.T) {
	t.Parallel()

	for _, socket := range []string{"relative.sock", "/tmp/../tmp/unclean.sock"} {
		exec := clitest.Execute(t, "daemon", "wait-ready", testSocketFlag, socket, "--no-config")
		requireSocketUsageError(t, exec.Err)
	}
}
