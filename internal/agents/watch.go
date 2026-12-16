//go:build linux || darwin

package agents

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/zigai/aht/v2/pkg/aht"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/logging"
)

const (
	DefaultInitialBackoff  = 500 * time.Millisecond
	DefaultMaxBackoff      = 5 * time.Second
	DefaultBackoffFactor   = 2.0
	DefaultShutdownTimeout = 2 * time.Second
)

var errWatchEndedUnexpectedly = errors.New("agent status watch ended unexpectedly")

type SnapshotHandler interface {
	HandleSnapshot(ctx context.Context, sessions []aht.Session) error

	ReconcileFocus(ctx context.Context) error

	ClearAll(ctx context.Context) error
}

type WatchOptions struct {
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	BackoffFactor  float64
	Quiet          bool
	FocusServer    *gotmux.Server
}

type watchHealth struct {
	handler    SnapshotHandler
	disconnect logging.Episode
	degrade    logging.Episode
}

type cleanupLoggedError struct{ err error }

func DefaultWatchOptions() WatchOptions {
	return WatchOptions{
		InitialBackoff: DefaultInitialBackoff,
		MaxBackoff:     DefaultMaxBackoff,
		BackoffFactor:  DefaultBackoffFactor,
		Quiet:          false,
		FocusServer:    nil,
	}
}

func (o WatchOptions) normalized() WatchOptions {
	if o.InitialBackoff <= 0 {
		o.InitialBackoff = DefaultInitialBackoff
	}

	if o.MaxBackoff <= 0 {
		o.MaxBackoff = DefaultMaxBackoff
	}

	if math.IsNaN(o.BackoffFactor) || o.BackoffFactor <= 1.0 {
		o.BackoffFactor = DefaultBackoffFactor
	}

	return o
}

func RunWatchLoop(
	ctx context.Context,
	source SnapshotSource,
	handler SnapshotHandler,
	opts WatchOptions,
) {
	opts = opts.normalized()
	backoff := opts.InitialBackoff
	health := watchHealth{
		handler:    handler,
		disconnect: logging.Episode{},
		degrade:    logging.Episode{},
	}

	if !opts.Quiet {
		zerolog.Ctx(ctx).Info().
			Str("component", "agents").
			Str("operation", "watch_loop").
			Str("status", "started").
			Msg("agent status watch loop started")
	}

	for {
		if ctx.Err() != nil {
			return
		}

		handlerFailed := false
		err := source.Watch(ctx, allSessionsFilter(), func(snapshot aht.StateSnapshot) error {
			backoff = opts.InitialBackoff
			err := health.apply(ctx, snapshot.Sessions)
			handlerFailed = err != nil

			return err
		})

		if ctx.Err() != nil {
			return
		}

		health.watchEnded(ctx, err, handlerFailed, backoff)

		timer := time.NewTimer(backoff)

		select {
		case <-ctx.Done():
			timer.Stop()

			return
		case <-timer.C:
			backoff = nextBackoff(backoff, opts.BackoffFactor, opts.MaxBackoff)
		}
	}
}

func (e cleanupLoggedError) Error() string       { return e.err.Error() }
func (e cleanupLoggedError) Unwrap() error       { return e.err }
func (e cleanupLoggedError) OutcomeLogged() bool { return true }

func (h *watchHealth) apply(ctx context.Context, sessions []aht.Session) error {
	if h.disconnect.Observe(nil) {
		zerolog.Ctx(ctx).Info().Str("component", "agents").Str("operation", "watch").
			Str("status", "recovered").
			Str("reason", "broker_available").Msg("AHT broker watch recovered")
	}

	err := h.handler.HandleSnapshot(ctx, sessions)
	if err != nil {
		err = oops.In("agents").
			Code("snapshot_apply_failed").
			With("operation", "apply_snapshot").
			Wrap(err)
	}

	if ctx.Err() != nil {
		return err
	}

	if !h.degrade.Observe(err) {
		return err
	}

	if err != nil {
		zerolog.Ctx(ctx).Warn().Str("component", "agents").Str("operation", "apply_snapshot").
			Str("status", "degraded").
			Str("reason", "snapshot_apply_failed").
			Func(logging.Cause(err)).Msg("agent status snapshot could not be applied")

		return err
	}

	zerolog.Ctx(ctx).Info().Str("component", "agents").Str("operation", "apply_snapshot").
		Str("status", "recovered").
		Str("reason", "snapshot_applied").Msg("agent status snapshot application recovered")

	return nil
}

func (h *watchHealth) watchEnded(
	ctx context.Context,
	err error,
	handlerFailed bool,
	backoff time.Duration,
) {
	if handlerFailed {
		return
	}

	reason := "watch_failed"

	if err == nil {
		err = errWatchEndedUnexpectedly
		reason = "watch_ended"
	}

	if !h.disconnect.Observe(err) {
		return
	}

	zerolog.Ctx(ctx).Warn().Str("component", "agents").Str("operation", "watch").
		Str("status", "disconnected").Str("reason", reason).Dur("retry_in", backoff).
		Func(logging.Cause(err)).Msg("AHT broker watch disconnected, will retry")
}

func RunStatusTracker(
	ctx context.Context,
	source SnapshotSource,
	handler SnapshotHandler,
	opts WatchOptions,
	clearOnShutdown bool,
) error {
	var focusGroup sync.WaitGroup
	if opts.FocusServer != nil {
		focusGroup.Go(func() {
			RunFocusWatch(ctx, opts.FocusServer, handler.ReconcileFocus, opts)
		})
	}

	RunWatchLoop(ctx, source, handler, opts)
	focusGroup.Wait()

	if !clearOnShutdown {
		return nil
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultShutdownTimeout)
	defer cancel()

	err := handler.ClearAll(shutdownCtx)
	if errors.Is(err, gotmux.ErrNoServer) {
		// Window styles live in the server, so they ended with it.
		zerolog.Ctx(shutdownCtx).Info().
			Str("component", "agents").
			Str("operation", "clear_styles").
			Str("status", "skipped").
			Str("reason", "tmux_server_exited").
			Msg("agent window style cleanup skipped")

		return nil
	}

	if err != nil {
		zerolog.Ctx(shutdownCtx).Warn().
			Str("component", "agents").
			Str("operation", "clear_styles").
			Str("status", "uncertain").
			Str("reason", "cleanup_failed").
			Func(logging.Cause(err)).Msg("agent window style cleanup failed")

		return cleanupLoggedError{
			err: oops.In("agents").
				Code("cleanup_failed").
				With("operation", "clear_styles").
				Wrap(err),
		}
	}

	return nil
}

func nextBackoff(current time.Duration, factor float64, limit time.Duration) time.Duration {
	next := float64(current) * factor
	if next >= float64(limit) {
		return limit
	}

	return time.Duration(next)
}
