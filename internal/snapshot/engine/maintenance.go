//go:build linux || darwin

package engine

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/snapshot/store"
)

var (
	ErrRetentionBudgetUnmet  = errors.New("protected snapshot bytes exceed retention budget")
	ErrCollectionQuarantined = errors.New("snapshot collection quarantined contradictory evidence")
)

type maintenanceError struct{ error }

func (e *maintenanceError) Unwrap() error       { return e.error }
func (e *maintenanceError) OutcomeLogged() bool { return true }

func Prune(
	ctx context.Context,
	repository *store.Repository,
	now time.Time,
	policy store.RetentionPolicy,
) (store.RetentionResult, error) {
	started := time.Now()

	zerolog.Ctx(ctx).Info().
		Str("component", "snapshot").
		Str("operation", "prune").
		Str("status", "started").
		Msg("snapshot prune started")

	if repository == nil {
		return store.RetentionResult{}, maintenanceFailure(
			ctx,
			"prune",
			"admission",
			started,
			ErrRepositoryRequired,
		)
	}

	result, err := repository.RetainPolicy(ctx, now, policy)
	if err != nil {
		return result, maintenanceFailure(ctx, "prune", "retention", started, err)
	}

	if policy.MaxBytes <= 0 && len(result.Retained) > 0 {
		usage, usageErr := repository.Usage(ctx)
		if usageErr != nil {
			zerolog.Ctx(ctx).Warn().
				Str("component", "snapshot").
				Str("operation", "prune").
				Str("status", "degraded").
				Func(logging.Cause(usageErr)).
				Msg("snapshot prune usage inspection failed")
		} else {
			result.RetainedBytes = usage.TotalBytes
			result.ProtectedBytes = usage.ProtectedBytes
		}
	}

	if result.BudgetUnmet {
		zerolog.Ctx(ctx).Warn().
			Str("component", "snapshot").
			Str("operation", "prune").
			Str("status", "degraded").
			Str("reason", "protected_overage").
			Func(retentionFields(result, started)).
			Msg("snapshot prune finished with protected overage")

		return result, &maintenanceError{error: oops.In("snapshot").
			Code("retention_budget_unmet").
			With("operation", "prune", "phase", "retention", "reason", "protected_overage").
			Wrap(ErrRetentionBudgetUnmet)}
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "snapshot").
		Str("operation", "prune").
		Str("status", "ok").
		Func(retentionFields(result, started)).
		Msg("snapshot prune finished")

	return result, nil
}

func GarbageCollect(
	ctx context.Context,
	repository *store.Repository,
	budget store.CollectionBudget,
) (store.CollectionResult, error) {
	started := time.Now()

	zerolog.Ctx(ctx).Info().
		Str("component", "snapshot").
		Str("operation", "gc").
		Str("status", "started").
		Msg("snapshot collection started")

	if repository == nil {
		return store.CollectionResult{}, maintenanceFailure(
			ctx,
			"gc",
			"admission",
			started,
			ErrRepositoryRequired,
		)
	}

	result, err := repository.Collect(ctx, budget)
	if err != nil {
		return result, maintenanceFailure(ctx, "gc", "collection", started, err)
	}

	return collectionOutcome(ctx, result, started)
}

func collectionOutcome(
	ctx context.Context,
	result store.CollectionResult,
	started time.Time,
) (store.CollectionResult, error) {
	if len(result.Quarantined) > 0 {
		zerolog.Ctx(ctx).Warn().
			Str("component", "snapshot").
			Str("operation", "gc").
			Str("status", "degraded").
			Str("reason", "quarantined").
			Func(collectionFields(result, started)).
			Array("quarantined_generations", collectionSkipsArray(result.Quarantined)).
			Msg("snapshot collection finished with quarantined evidence")

		return result, &maintenanceError{error: oops.In("snapshot").
			Code("collection_quarantined").
			With("operation", "gc", "phase", "collection", "reason", "quarantined").
			Wrap(ErrCollectionQuarantined)}
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "snapshot").
		Str("operation", "gc").
		Str("status", "ok").
		Func(collectionFields(result, started)).
		Msg("snapshot collection finished")

	return result, nil
}

func retentionFields(result store.RetentionResult, started time.Time) func(*zerolog.Event) {
	return func(event *zerolog.Event) {
		event.Int("removed", len(result.Removed)).
			Int("retained", len(result.Retained)).
			Int("protected", len(result.Protected)).
			Int64("retained_bytes", result.RetainedBytes).
			Int64("protected_bytes", result.ProtectedBytes).
			Int64("duration_ms", time.Since(started).Milliseconds())
	}
}

func collectionFields(result store.CollectionResult, started time.Time) func(*zerolog.Event) {
	return func(event *zerolog.Event) {
		event.Int("removed", len(result.Removed)).
			Int64("bytes", result.Bytes).
			Int("deferred", len(result.Deferred)).
			Int("preserved", len(result.Preserved)).
			Int("quarantined", len(result.Quarantined)).
			Int64("duration_ms", time.Since(started).Milliseconds())
	}
}

func collectionSkipsArray(skips []store.CollectionSkip) *zerolog.Array {
	array := zerolog.Arr()
	for _, skip := range skips {
		array = array.Dict(
			zerolog.Dict().Str("generation", skip.Generation).Str("reason", skip.Reason),
		)
	}

	return array
}

func maintenanceFailure(
	ctx context.Context,
	operation string,
	phase string,
	started time.Time,
	err error,
) error {
	reason := "repository_failed"

	switch {
	case errors.Is(err, store.ErrUncertain):
		reason = "publication_uncertain"
	case errors.Is(err, context.Canceled):
		reason = "operation_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "operation_timed_out"
	case errors.Is(err, store.ErrCorrupt):
		reason = "repository_corrupt"
	case errors.Is(err, store.ErrConflict):
		reason = "repository_conflict"
	}

	level, status, message := zerolog.ErrorLevel, "failed", "snapshot maintenance failed"
	if reason == "operation_canceled" && onlyCanceled(err) {
		level, status, message = zerolog.InfoLevel, "canceled", "snapshot maintenance canceled"
	}

	zerolog.Ctx(ctx).WithLevel(level).
		Str("component", "snapshot").
		Str("operation", operation).
		Str("status", status).
		Str("phase", phase).
		Str("reason", reason).
		Int64("duration_ms", time.Since(started).Milliseconds()).
		Func(logging.Cause(err)).
		Msg(message)

	return &maintenanceError{error: oops.In("snapshot").Code(reason).
		With("operation", operation, "phase", phase).
		Wrap(err)}
}
