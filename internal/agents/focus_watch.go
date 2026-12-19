//go:build linux || darwin

package agents

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/logging"
)

const (
	focusHookIndex      = 7502
	focusWatchChannel   = "sesh-agent-focus"
	focusWatchRefresh   = 5 * time.Minute
	focusCleanupTimeout = 2 * time.Second
)

var focusHookNames = []string{
	"session-window-changed",
	"client-session-changed",
	"client-attached",
}

type focusWatchHealth struct {
	watch     logging.Episode
	reconcile logging.Episode
}

func RunFocusWatch(
	ctx context.Context,
	server *gotmux.Server,
	reconcile func(context.Context) error,
	opts WatchOptions,
) {
	if server == nil || reconcile == nil {
		return
	}

	hookSeq, err := focusHookCommands()
	if err != nil {
		return
	}

	defer removeFocusHooks(ctx, server)

	opts = opts.normalized()
	backoff := opts.InitialBackoff
	health := focusWatchHealth{
		watch:     logging.Episode{},
		reconcile: logging.Episode{},
	}

	for ctx.Err() == nil {
		err := installFocusHooks(ctx, server, hookSeq)
		if err == nil {
			backoff = opts.InitialBackoff

			health.observeWatch(ctx, nil, 0)
			err = awaitFocusChanges(ctx, server, reconcile, &health)
		}

		if ctx.Err() != nil {
			return
		}

		if err == nil {
			continue
		}

		if errors.Is(err, gotmux.ErrTransportUnsupported) {
			health.observeWatch(ctx, err, 0)

			return
		}

		health.observeWatch(ctx, err, backoff)

		if !waitFocusBackoff(ctx, backoff) {
			return
		}

		backoff = nextBackoff(backoff, opts.BackoffFactor, opts.MaxBackoff)
	}
}

func focusHookCommands() (gotmux.CommandSequence, error) {
	cmd, err := gotmux.NewCommand("wait-for", "-S", "--", focusWatchChannel)
	if err != nil {
		return gotmux.CommandSequence{}, oops.In("agents").
			Code("invalid_hook").
			With("operation", "focus_hook_command").
			Wrap(err)
	}

	seq, err := gotmux.Sequence(cmd)
	if err != nil {
		return gotmux.CommandSequence{}, oops.In("agents").
			Code("invalid_hook").
			With("operation", "focus_hook_command").
			Wrap(err)
	}

	return seq, nil
}

func installFocusHooks(
	ctx context.Context,
	server *gotmux.Server,
	hookSeq gotmux.CommandSequence,
) error {
	hooks := server.GlobalHooks()

	for _, name := range focusHookNames {
		if err := hooks.Set(ctx, name, focusHookIndex, hookSeq); err != nil {
			return oops.In("agents").
				Code("tmux_failed").
				With("operation", "set_focus_hook").
				With("hook", name).
				Wrap(err)
		}
	}

	return nil
}

func removeFocusHooks(ctx context.Context, server *gotmux.Server) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), focusCleanupTimeout)
	defer cancel()

	hooks := server.GlobalHooks()

	for _, name := range focusHookNames {
		err := hooks.Unset(cleanupCtx, name, focusHookIndex)
		if err == nil || errors.Is(err, gotmux.ErrNoServer) || errors.Is(err, gotmux.ErrNotFound) {
			continue
		}

		// A server that is stopping fails each remaining unset the same way, so one report covers
		// them, and hooks die with the server.
		if _, probeErr := server.Probe(cleanupCtx); errors.Is(probeErr, gotmux.ErrNoServer) {
			return
		}

		zerolog.Ctx(cleanupCtx).Warn().
			Str("component", "agents").
			Str("operation", "unset_focus_hook").
			Str("status", "degraded").
			Str("hook", name).
			Func(logging.Cause(err)).
			Msg("agent focus hook cleanup failed")

		return
	}
}

func awaitFocusChanges(
	ctx context.Context,
	server *gotmux.Server,
	reconcile func(context.Context) error,
	health *focusWatchHealth,
) error {
	waitCtx, cancel := context.WithTimeout(ctx, focusWatchRefresh)
	defer cancel()

	for {
		err := stepFocusWatch(waitCtx, server, reconcile, health)
		if waitCtx.Err() != nil {
			return nil
		}

		if err != nil {
			return err
		}
	}
}

func stepFocusWatch(
	ctx context.Context,
	server *gotmux.Server,
	reconcile func(context.Context) error,
	health *focusWatchHealth,
) error {
	stepCtx, cancel := context.WithCancel(ctx)
	wakeup := make(chan struct{})

	defer func() {
		cancel()
		<-wakeup
	}()

	var waitErr error

	// Arm wait-for before reconciling so a rapid switch during reconciliation is not lost.
	go func() {
		defer close(wakeup)

		waitErr = server.WaitFor(stepCtx, focusWatchChannel)
	}()

	recErr := reconcile(stepCtx)
	if stepCtx.Err() == nil {
		health.observeReconcile(ctx, recErr)
	}

	<-wakeup

	if waitErr != nil && stepCtx.Err() == nil {
		return oops.In("agents").
			Code("tmux_failed").
			With("operation", "wait_focus_hook").
			Wrap(waitErr)
	}

	return nil
}

func waitFocusBackoff(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (h *focusWatchHealth) observeWatch(ctx context.Context, err error, retryIn time.Duration) {
	if !h.watch.Observe(err) {
		return
	}

	if err != nil {
		event := zerolog.Ctx(ctx).Warn().
			Str("component", "agents").
			Str("operation", "focus_watch").
			Str("status", "degraded").
			Str("reason", "focus_watch_failed").
			Func(logging.Cause(err))
		if retryIn > 0 {
			event = event.Dur("retry_in", retryIn)
		}

		event.Msg("agent focus watch degraded")

		return
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "agents").
		Str("operation", "focus_watch").
		Str("status", "recovered").
		Msg("agent focus watch recovered")
}

func (h *focusWatchHealth) observeReconcile(ctx context.Context, err error) {
	if !h.reconcile.Observe(err) {
		return
	}

	if err != nil {
		zerolog.Ctx(ctx).Warn().
			Str("component", "agents").
			Str("operation", "reconcile_focus").
			Str("status", "degraded").
			Str("reason", "focus_reconcile_failed").
			Func(logging.Cause(err)).
			Msg("agent focus reconciliation degraded")

		return
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "agents").
		Str("operation", "reconcile_focus").
		Str("status", "recovered").
		Msg("agent focus reconciliation recovered")
}
