//go:build linux || darwin

package agents_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/agents"
)

func fakeTmuxServer(t *testing.T, script string) (*gotmux.Server, string) {
	t.Helper()

	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	binary := filepath.Join(dir, "tmux")
	body := "#!/bin/sh\necho \"$*\" >> '" + calls + "'\n" + script

	if err := os.WriteFile(binary, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	server, err := gotmux.New(gotmux.Config{
		Binary:     binary,
		SocketPath: filepath.Join(dir, "tmux.sock"),
	})
	if err != nil {
		t.Fatal(err)
	}

	return server, calls
}

func unsetCalls(t *testing.T, calls string) int {
	t.Helper()

	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}

	count := 0

	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.Contains(line, "set-hook") {
			count++
		}
	}

	return count
}

func TestRemoveFocusHooksReportsAStoppingServerOnceAndStops(t *testing.T) {
	server, calls := fakeTmuxServer(t, "kill -9 $$\n")

	var output bytes.Buffer

	ctx := zerolog.New(&output).WithContext(t.Context())
	agents.RemoveFocusHooks(ctx, server)

	if got := unsetCalls(t, calls); got != 1 {
		raw, _ := os.ReadFile(calls)
		t.Fatalf("unset attempts = %d, want 1 before cleanup gives up; calls=%q", got, string(raw))
	}

	if got := strings.Count(output.String(), `"operation":"unset_focus_hook"`); got != 1 {
		t.Fatalf("unset warnings = %d, want 1: %s", got, output.String())
	}
}

func TestRemoveFocusHooksIsQuietWhenTheServerExited(t *testing.T) {
	script := `case "$*" in
*set-hook*) kill -9 $$ ;;
*) echo "no server running on $TMUX_TMPDIR" >&2; exit 1 ;;
esac
`
	server, calls := fakeTmuxServer(t, script)

	var output bytes.Buffer

	ctx := zerolog.New(&output).WithContext(t.Context())
	agents.RemoveFocusHooks(ctx, server)

	if got := unsetCalls(t, calls); got != 1 {
		raw, _ := os.ReadFile(calls)
		t.Fatalf("unset attempts = %d, want 1 before cleanup gives up; calls=%q", got, string(raw))
	}

	if output.Len() != 0 {
		t.Fatalf("cleanup after the server exited logged: %s", output.String())
	}
}
