package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
)

func TestSetupTmuxRenderingPersistsSuccessAndKeepsJSONSeparate(t *testing.T) {
	cfg, path := runtimeConfig(t, "info")

	var stdout, stderr bytes.Buffer
	if err := ExecuteApplication(
		t.Context(),
		[]string{"setup", "tmux", testConfigFlag, cfg, testJSONFlag},
		nil,
		&stdout,
		&stderr,
	); err != nil {
		t.Fatal(err)
	}

	if !singleRuntimeEnvelope(t, stdout.Bytes()).OK || stderr.Len() != 0 {
		t.Fatal("setup JSON result contaminated")
	}

	assertRuntimeLog(t, path, "cli", "setup_tmux", "info", "ok")
}

func TestHooksPersistExecutionWithoutRepeatingSuccessOrLeakingOutput(t *testing.T) {
	base := t.TempDir()
	cfg := filepath.Join(base, "config.toml")
	path := filepath.Join(base, "hook.jsonl")

	data := fmt.Sprintf(
		"[settings]\nlog_level = \"info\"\n[paths]\nlog_file = %q\n"+
			"[[hooks.session_switch_pre]]\ncommand = \"printf\"\nargs = [\"PRIVATE_HOOK_OUTPUT\"]\n",
		path,
	)
	if err := os.WriteFile(cfg, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	args := []string{
		"hooks",
		"run",
		"session_switch_pre",
		"--session",
		"PRIVATE_SESSION",
		"--source",
		"PRIVATE_SOURCE",
		testConfigFlag,
		cfg,
		testJSONFlag,
	}
	if err := ExecuteApplication(t.Context(), args, nil, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}

	if !singleRuntimeEnvelope(t, stdout.Bytes()).OK || stderr.Len() != 0 {
		t.Fatal("hook logging contaminated the JSON result")
	}

	logs, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	assertHookExecutionRecords(t, logs, cfg)
}

func assertHookExecutionRecords(t *testing.T, logs []byte, cfg string) {
	t.Helper()

	lines := bytes.Split(bytes.TrimSpace(logs), []byte("\n"))
	if len(lines) != 3 || bytes.Contains(logs, []byte("PRIVATE_HOOK_OUTPUT")) ||
		bytes.Contains(logs, []byte(cfg)) {
		t.Fatalf("unexpected hook records: %s", logs)
	}

	assertRuntimeRecord(t, lines[0], "cli", "execute_hooks", "info", "started")

	for i, status := range []string{"started", "ok"} {
		var record map[string]any
		if err := json.Unmarshal(lines[i+1], &record); err != nil {
			t.Fatal(err)
		}

		if record["component"] != "hooks" || record["operation"] != "execute" ||
			record["level"] != "info" ||
			record["status"] != status ||
			record["session"] != "PRIVATE_SESSION" ||
			record["source"] != "PRIVATE_SOURCE" {
			t.Fatalf("incorrect hook boundary: %s", lines[i+1])
		}
	}
}

func TestAgentTrackerQuietPreservesFailureRecord(t *testing.T) {
	cfg, path := runtimeConfig(t, "info")
	root := newRootCommand()

	cmd, _, err := root.Find([]string{"daemon", "agent-window-status"})
	if err != nil {
		t.Fatal(err)
	}

	outcome := errSensitiveRaw
	cmd.RunE = func(*cobra.Command, []string) error { return outcome }

	root.SetArgs([]string{"daemon", "agent-window-status", testConfigFlag, cfg, "--quiet"})

	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	runtime := commandRuntime{cmd: root}
	root.PersistentPreRunE = runtime.prepare

	_, runErr := root.ExecuteContextC(t.Context())
	if !errors.Is(runErr, outcome) {
		t.Fatalf("lost tracker outcome: %v", runErr)
	}

	if err := runtime.finish(runErr); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	assertRuntimeRecord(t, lines[len(lines)-1], "cli", "agent_status_run", "error", "failed")
}
