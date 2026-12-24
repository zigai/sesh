//go:build linux || darwin

package agents

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/samber/oops"
	"github.com/zigai/aht/v2/pkg/aht"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/integration/process"
)

const (
	stopKeyStepDelay = 200 * time.Millisecond
	stopPollInterval = 50 * time.Millisecond
	stopExitTimeout  = 2 * time.Second
	stopFallbackWait = time.Second

	keyCtrlD gotmux.Key = "C-d"
)

var ErrAgentDidNotStop = errors.New("agent process did not exit")

type StopPaneOptions struct {
	Server    *gotmux.Server
	Source    SessionSource
	SessionID string
	PaneID    string
}

type StopPaneOutcome struct {
	Harness string
	Stopped bool
}

type stopKeyStep struct {
	keys  []gotmux.Key
	delay time.Duration
}

// StopPane gracefully stops the foreground coding agent running in a tmux pane
// using a harness-aware key sequence, falling back to SIGTERM only for a
// verified foreground child process before reporting failure if it stays alive.
func StopPane(ctx context.Context, opts StopPaneOptions) (StopPaneOutcome, error) {
	var out StopPaneOutcome

	pane, info, err := resolveLiveStopPane(ctx, opts)
	if err != nil {
		return out, err
	}

	if info.Dead || info.PID <= 0 {
		return out, nil
	}

	harness := observedPaneHarness(ctx, opts.Source, opts.Server.Endpoint().SocketPath, opts.PaneID)
	out.Harness = string(harness)

	foreground, hasForeground := observeStopForeground(ctx, info.PID)
	if !hasForeground {
		return out, nil
	}

	exited, err := sendStopSteps(ctx, pane, foreground, stopStepsForHarness(harness))
	if err != nil {
		return out, err
	}

	if exited {
		out.Stopped = true

		return out, nil
	}

	if err := waitOrTerminateForeground(ctx, foreground); err != nil {
		return out, err
	}

	out.Stopped = true

	return out, nil
}

func resolveLiveStopPane(
	ctx context.Context,
	opts StopPaneOptions,
) (gotmux.Pane, gotmux.PaneInfo, error) {
	var (
		emptyPane gotmux.Pane
		empty     gotmux.PaneInfo
	)

	if opts.Server == nil || !gotmux.PaneID(opts.PaneID).Valid() {
		return emptyPane, empty, oops.In("agents").
			Code("invalid_argument").
			With("operation", "stop_pane").
			Wrap(ErrPaneNotLive)
	}

	pane, err := opts.Server.Pane(ctx, gotmux.PaneID(opts.PaneID))
	if err != nil {
		if errors.Is(err, gotmux.ErrNotFound) {
			return emptyPane, empty, oops.In("agents").
				Code("not_found").
				With("operation", "stop_pane").
				Wrap(ErrPaneNotLive)
		}

		return emptyPane, empty, oops.In("agents").
			Code("tmux_failed").
			With("operation", "stop_pane").
			Wrap(err)
	}

	info, err := pane.Info(ctx)
	if err != nil {
		return emptyPane, empty, oops.In("agents").
			Code("tmux_failed").
			With("operation", "stop_pane").
			Wrap(err)
	}

	if opts.SessionID != "" {
		if sid, ok := info.SessionID.Get(); ok && string(sid) != opts.SessionID {
			return emptyPane, empty, oops.In("agents").
				Code("target_changed").
				With("operation", "stop_pane").
				Wrap(ErrPaneNotLive)
		}
	}

	return pane, info, nil
}

func sendStopSteps(
	ctx context.Context,
	pane gotmux.Pane,
	foreground *process.Observation,
	steps []stopKeyStep,
) (bool, error) {
	for index, step := range steps {
		if index > 0 && step.delay > 0 {
			exited, err := waitProcessExited(ctx, foreground.PID, foreground.Birth, step.delay)
			if err != nil {
				return false, oops.In("agents").With("operation", "stop_pane").Wrap(err)
			}

			if exited {
				return true, nil
			}
		}

		if err := pane.SendKeys(ctx, step.keys...); err != nil {
			return false, oops.In("agents").
				Code("tmux_failed").
				With("operation", "stop_pane").
				Wrap(err)
		}
	}

	return false, nil
}

func waitOrTerminateForeground(ctx context.Context, foreground *process.Observation) error {
	exited, err := waitProcessExited(ctx, foreground.PID, foreground.Birth, stopExitTimeout)
	if err != nil {
		return oops.In("agents").With("operation", "stop_pane").Wrap(err)
	}

	if exited || processHasExited(ctx, foreground.PID, foreground.Birth) {
		return nil
	}

	if err := syscall.Kill(
		foreground.PID,
		syscall.SIGTERM,
	); err != nil &&
		!errors.Is(err, syscall.ESRCH) {
		return oops.In("agents").With("operation", "stop_pane").Wrap(err)
	}

	exited, err = waitProcessExited(ctx, foreground.PID, foreground.Birth, stopFallbackWait)
	if err != nil {
		return oops.In("agents").With("operation", "stop_pane").Wrap(err)
	}

	if !exited {
		return oops.In("agents").With("operation", "stop_pane").Wrap(ErrAgentDidNotStop)
	}

	return nil
}

func observedPaneHarness(
	ctx context.Context,
	source SessionSource,
	socket string,
	paneID string,
) aht.Harness {
	if source == nil {
		return ""
	}

	var filter aht.Filter

	filter.Presence = aht.PresenceLive
	filter.MultiplexerPane = paneID

	sessions, err := source.List(ctx, filter)
	if err != nil {
		return ""
	}

	normalized := NormalizeServerSocket(socket)

	for _, observed := range sessions {
		if observed.Location.Kind != aht.MultiplexerTmux || observed.Location.PaneID != paneID {
			continue
		}

		if normalized != "" && observed.Location.ServerID != "" &&
			NormalizeServerSocket(observed.Location.ServerID) != normalized {
			continue
		}

		if observed.Harness != "" {
			return observed.Harness
		}
	}

	return ""
}

func stopStepsForHarness(harness aht.Harness) []stopKeyStep {
	switch harness {
	case aht.HarnessAgy, aht.HarnessClaude:
		return []stopKeyStep{
			{keys: []gotmux.Key{gotmux.KeyCtrlC}, delay: 0},
			{keys: []gotmux.Key{gotmux.KeyCtrlC}, delay: stopKeyStepDelay},
		}
	case aht.HarnessPi:
		return []stopKeyStep{
			{keys: []gotmux.Key{keyCtrlD}, delay: 0},
		}
	case aht.HarnessOmp:
		return []stopKeyStep{
			{keys: []gotmux.Key{keyCtrlD}, delay: 0},
			{keys: []gotmux.Key{gotmux.KeyCtrlC}, delay: stopKeyStepDelay},
			{keys: []gotmux.Key{gotmux.KeyCtrlC}, delay: stopKeyStepDelay},
		}
	default:
		return []stopKeyStep{
			{keys: []gotmux.Key{gotmux.KeyCtrlC}, delay: 0},
		}
	}
}

func observeStopForeground(ctx context.Context, panePID int) (*process.Observation, bool) {
	paneBirth, err := process.ReadIdentity(ctx, panePID)
	if err != nil {
		return nil, false
	}

	foreground, err := process.ObserveForeground(ctx, process.ForegroundRequest{
		PanePID:           panePID,
		ExpectedPaneBirth: paneBirth,
		EnvironmentKeys:   nil,
	})
	if err != nil || foreground == nil || foreground.PID <= 0 || foreground.PID == panePID {
		return nil, false
	}

	return foreground, true
}

func processHasExited(ctx context.Context, pid int, birth process.Identity) bool {
	current, err := process.ReadIdentity(ctx, pid)

	return errors.Is(err, process.ErrProcessVanished) ||
		errors.Is(err, process.ErrProcessZombie) ||
		(err == nil && current != birth)
}

func waitProcessExited(
	ctx context.Context,
	pid int,
	birth process.Identity,
	timeout time.Duration,
) (bool, error) {
	if processHasExited(ctx, pid, birth) {
		return true, nil
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	ticker := time.NewTicker(stopPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("wait for process exit: %w", ctx.Err())
		case <-deadline.C:
			return processHasExited(ctx, pid, birth), nil
		case <-ticker.C:
			if processHasExited(ctx, pid, birth) {
				return true, nil
			}
		}
	}
}
