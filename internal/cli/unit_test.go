package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBareCommandsPrintHelp(t *testing.T) {
	for _, cmdPath := range [][]string{
		{snapshotCmd},
		{"agent"},
	} {
		t.Run(strings.Join(cmdPath, " "), func(t *testing.T) {
			stdout, stderr, err := executeCommand(t, cmdPath...)
			if ExitCode(err) != exitCodeUsage {
				t.Fatalf("exit code = %d, want usage error: %v", ExitCode(err), err)
			}

			if !strings.Contains(stderr, "subcommand required") {
				t.Fatalf("stderr missing subcommand diagnostic: %s", stderr)
			}

			if !strings.Contains(stdout, "Usage:") {
				t.Fatalf("output missing Usage:\n%s", stdout)
			}
		})
	}
}

func TestUnknownCommandsAndFlagsExitCodeUsage(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"root unknown command", []string{"unknowncmd"}, "unknown command"},
		{"snapshot unknown command", []string{snapshotCmd, "badsub"}, "unknown command"},
		{"agent unknown command", []string{"agent", "badact"}, "unknown command"},
		{"root unknown flag", []string{"--nonexistent"}, "unknown flag"},
		{"root global json rejected", []string{testJSONFlag}, "unknown flag"},
		{"snapshot unknown flag", []string{snapshotCmd, "--bogus"}, "unknown flag"},
		{"snapshot save unknown flag", []string{snapshotCmd, "save", "--bogus"}, "unknown flag"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := executeCommand(t, tc.args...)
			if err == nil {
				t.Fatalf("expected error for %v, got nil", tc.args)
			}

			code := ExitCode(err)
			if code != exitCodeUsage {
				t.Fatalf("ExitCode = %d, want %d (usage)", code, exitCodeUsage)
			}

			if stdout != "" {
				t.Fatalf("stdout should be empty on error, got: %q", stdout)
			}

			if !strings.Contains(stderr, tc.want) {
				t.Fatalf("stderr missing %q, got: %q", tc.want, stderr)
			}

			if strings.Count(stderr, "Usage:") > 0 {
				t.Fatalf("stderr dumped duplicate Cobra usage:\n%s", stderr)
			}
		})
	}
}

func TestSnapshotReadCommandsDefaultToConfiguredRepository(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)

	for _, cmdArgs := range [][]string{
		{snapshotCmd, "list", "--no-config"},
		{snapshotCmd, "history", "--no-config"},
		{snapshotCmd, "verify", "--no-config"},
	} {
		t.Run(strings.Join(cmdArgs, " "), func(t *testing.T) {
			_, stderr, err := executeCommand(t, cmdArgs...)
			if ExitCode(err) == exitCodeUsage {
				t.Fatalf("%v without --repository is a usage error: %v / %q", cmdArgs, err, stderr)
			}

			if _, statErr := os.Stat(
				filepath.Join(dataHome, "sesh", "snapshots"),
			); !errors.Is(
				statErr,
				os.ErrNotExist,
			) {
				t.Fatalf("read command created the default repository: %v", statErr)
			}
		})
	}
}
