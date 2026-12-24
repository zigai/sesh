//go:build linux || darwin

package agents

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/zigai/aht/v2/pkg/aht"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/integration/process"
)

func TestStopStepsForHarness(t *testing.T) {
	t.Parallel()

	cases := []struct {
		harness  aht.Harness
		wantKeys []gotmux.Key
	}{
		{harness: aht.HarnessAgy, wantKeys: []gotmux.Key{gotmux.KeyCtrlC, gotmux.KeyCtrlC}},
		{harness: aht.HarnessClaude, wantKeys: []gotmux.Key{gotmux.KeyCtrlC, gotmux.KeyCtrlC}},
		{harness: aht.HarnessPi, wantKeys: []gotmux.Key{keyCtrlD}},
		{
			harness:  aht.HarnessOmp,
			wantKeys: []gotmux.Key{keyCtrlD, gotmux.KeyCtrlC, gotmux.KeyCtrlC},
		},
		{harness: aht.HarnessCodex, wantKeys: []gotmux.Key{gotmux.KeyCtrlC}},
		{harness: "", wantKeys: []gotmux.Key{gotmux.KeyCtrlC}},
	}

	for _, tc := range cases {
		steps := stopStepsForHarness(tc.harness)
		if len(steps) != len(tc.wantKeys) {
			t.Fatalf("harness %q: got %d steps, want %d", tc.harness, len(steps), len(tc.wantKeys))
		}

		for i, want := range tc.wantKeys {
			if len(steps[i].keys) != 1 || steps[i].keys[0] != want {
				t.Fatalf(
					"harness %q step %d: keys = %v, want [%s]",
					tc.harness,
					i,
					steps[i].keys,
					want,
				)
			}

			if i == 0 && steps[i].delay != 0 {
				t.Fatalf("harness %q step 0 delay = %v, want 0", tc.harness, steps[i].delay)
			}

			if i > 0 && steps[i].delay <= 0 {
				t.Fatalf("harness %q step %d delay = %v, want > 0", tc.harness, i, steps[i].delay)
			}
		}
	}
}

func TestStopPaneRejectsMissingServerOrInvalidPane(t *testing.T) {
	t.Parallel()

	if _, err := StopPane(
		t.Context(),
		StopPaneOptions{PaneID: "%1"},
	); !errors.Is(
		err,
		ErrPaneNotLive,
	) {
		t.Fatalf("StopPane without server = %v, want ErrPaneNotLive", err)
	}

	if _, err := StopPane(
		t.Context(),
		StopPaneOptions{PaneID: "not-a-pane"},
	); !errors.Is(
		err,
		ErrPaneNotLive,
	) {
		t.Fatalf("StopPane with invalid pane = %v, want ErrPaneNotLive", err)
	}
}

func TestWaitProcessExitedDoesNotTreatCancelAsExit(t *testing.T) {
	t.Parallel()

	pid := os.Getpid()

	birth, err := process.ReadIdentity(t.Context(), pid)
	if err != nil {
		t.Fatalf("ReadIdentity: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	exited, waitErr := waitProcessExited(ctx, pid, birth, 50*time.Millisecond)
	if exited || waitErr == nil {
		t.Fatalf("waitProcessExited(canceled) = (%v, %v), want (false, err)", exited, waitErr)
	}
}
