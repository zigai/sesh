//go:build linux || darwin

package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/snapshot/model"
	"github.com/zigai/sesh/internal/snapshot/store"
)

const (
	rewriteIDBytes = 16

	catalogOperationActive = "active"
	catalogRewritePending  = "pending"
	catalogAttemptPending  = "pending"

	barrierOperationPin   = "operation_pin"
	barrierPendingRewrite = "pending_rewrite"
)

// DeleteRequest deletes an attached live session only when Force is set.
type DeleteRequest struct {
	Session NamedSession
	Force   bool
}

type deleteStep struct {
	Generation string
	SessionIDs []string
}

type liveSessionTarget struct {
	session   gotmux.Session
	serverPID int
}

func initialDeleteOutcome() DeleteOutcome {
	return DeleteOutcome{
		LivePresent:          false,
		LiveKilled:           false,
		LiveSessionID:        "",
		SavedFound:           false,
		SavedDeleted:         false,
		SavedGenerations:     0,
		SavedSessions:        0,
		PreservedGenerations: nil,
		PendingRewrites:      nil,
		HistoryUpdated:       false,
	}
}

func logDeleteSuccess(ctx context.Context, operation string, out DeleteOutcome) {
	if out.LiveSessionID != "" {
		ctx = withSessionLogID(ctx, out.LiveSessionID)
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "session").
		Str("operation", operation).
		Str("status", "ok").
		Func(sessionLogFields(ctx)).
		Bool("live_killed", out.LiveKilled).
		Bool("saved_deleted", out.SavedDeleted).
		Int("saved_generations", out.SavedGenerations).
		Int("saved_sessions", out.SavedSessions).
		Msg("session deleted")
}

// Delete removes the live session and the session from the current saved generation. A nil
// repo deletes only the live session. When Session.ExpectedID is set, a missing live session
// also fails with ErrSessionReplaced.
func (w *Workflow) Delete(
	ctx context.Context,
	repo *store.Repository,
	req DeleteRequest,
) (DeleteOutcome, error) {
	name, expectedSessionID, force := req.Session.Name, req.Session.ExpectedID, req.Force
	out := initialDeleteOutcome()

	if w.server == nil {
		return out, oops.In("session").Code("endpoint_required").Wrap(errServerRequired)
	}

	ctx = withSessionLog(ctx, name, expectedSessionID)

	lease, leaseErr := w.acquireDeleteLease(ctx)
	if leaseErr != nil {
		return out, w.fail(ctx, "delete", leaseErr)
	}

	endpointScope, scopeErr := model.EndpointScope(w.server.Endpoint().SocketPath)
	if scopeErr != nil {
		err := oops.In("session").
			Code("invalid_endpoint").
			With("operation", "scope_endpoint").
			Wrap(scopeErr)

		return out, w.fail(ctx, "delete", errors.Join(err, closeLease(lease)))
	}

	live, plan, prepErr := w.prepareDeleteTargetAndPlan(
		ctx,
		repo,
		name,
		expectedSessionID,
		endpointScope,
		force,
		&out,
	)
	if prepErr != nil {
		return out, w.fail(ctx, "delete", errors.Join(prepErr, closeLease(lease)))
	}

	// History goes first: once the session is gone, a retry cannot find it to clear its history.
	if histErr := w.deleteHistory(ctx, name); histErr != nil {
		return out, w.fail(
			ctx,
			"delete",
			errors.Join(
				oops.In("session").
					Code("history_failed").
					With("operation", "delete_history").
					Wrap(histErr),
				closeLease(lease),
			),
		)
	}

	out.HistoryUpdated = true

	if applyErr := applySavedDelete(ctx, repo, plan, &out); applyErr != nil {
		return out, w.fail(ctx, "delete", errors.Join(applyErr, closeLease(lease)))
	}

	if killErr := w.revalidateAndDeleteLive(
		ctx,
		repo,
		live,
		name,
		endpointScope,
		force,
		&out,
	); killErr != nil {
		return out, w.fail(ctx, "delete", errors.Join(killErr, closeLease(lease)))
	}

	if closeErr := closeLease(lease); closeErr != nil {
		return out, w.fail(ctx, "delete", closeErr)
	}

	logDeleteSuccess(ctx, "delete", out)

	return out, nil
}

// DeleteSaved removes the named session from the current saved generation and leaves a live
// session with the same name running. A nil repo finds no saved session.
func (w *Workflow) DeleteSaved(
	ctx context.Context,
	repo *store.Repository,
	name string,
) (DeleteOutcome, error) {
	out := initialDeleteOutcome()

	if w.server == nil {
		return out, oops.In("session").Code("endpoint_required").Wrap(errServerRequired)
	}

	ctx = withSessionLog(ctx, name, "")

	lease, leaseErr := w.acquireDeleteLease(ctx)
	if leaseErr != nil {
		return out, w.fail(ctx, "delete_saved", leaseErr)
	}

	deleteErr := w.deleteSavedSession(ctx, repo, name, &out)

	if err := errors.Join(deleteErr, closeLease(lease)); err != nil {
		return out, w.fail(ctx, "delete_saved", err)
	}

	logDeleteSuccess(ctx, "delete_saved", out)

	return out, nil
}

func (w *Workflow) deleteSavedSession(
	ctx context.Context,
	repo *store.Repository,
	name string,
	out *DeleteOutcome,
) error {
	endpointScope, err := model.EndpointScope(w.server.Endpoint().SocketPath)
	if err != nil {
		return oops.In("session").
			Code("invalid_endpoint").
			With("operation", "scope_endpoint").
			Wrap(err)
	}

	plan, err := planSavedDelete(ctx, repo, name, endpointScope, out)
	if err != nil {
		return err
	}

	if !out.SavedFound {
		return oops.In("session").
			Code("not_found").
			Wrapf(ErrSessionNotFound, "saved session %q not found", name)
	}

	return applySavedDelete(ctx, repo, plan, out)
}

func (w *Workflow) prepareDeleteTargetAndPlan(
	ctx context.Context,
	repo *store.Repository,
	name string,
	expectedSessionID string,
	endpointScope string,
	force bool,
	out *DeleteOutcome,
) (liveSessionTarget, []deleteStep, error) {
	live, liveErr := w.prepareLiveDelete(ctx, name, force, out)
	if liveErr != nil {
		return liveSessionTarget{}, nil, liveErr
	}

	if expectedSessionID != "" && (!out.LivePresent || out.LiveSessionID != expectedSessionID) {
		return liveSessionTarget{}, nil, oops.In("session").
			Code("target_replaced").
			With("operation", "preflight_session").
			Wrap(ErrSessionReplaced)
	}

	plan, planErr := planSavedDelete(ctx, repo, name, endpointScope, out)
	if planErr != nil {
		return liveSessionTarget{}, nil, planErr
	}

	if !out.LivePresent && !out.SavedFound {
		return liveSessionTarget{}, nil, oops.In("session").
			Code("not_found").
			Wrapf(ErrSessionNotFound, "session %q not found", name)
	}

	return live, plan, nil
}

func (w *Workflow) revalidateAndDeleteLive(
	ctx context.Context,
	repo *store.Repository,
	live liveSessionTarget,
	name string,
	endpointScope string,
	force bool,
	out *DeleteOutcome,
) error {
	if revalErr := revalidateSavedDeletions(ctx, repo, name, endpointScope); revalErr != nil {
		return revalErr
	}

	if targetErr := w.revalidateLiveTarget(ctx, live, name, out.LivePresent); targetErr != nil {
		return targetErr
	}

	if attachErr := revalidateLiveNotAttached(
		ctx,
		live.session,
		force,
		out.LivePresent,
	); attachErr != nil {
		return attachErr
	}

	if out.LivePresent {
		if killErr := live.session.Kill(ctx); killErr != nil {
			return oops.In("session").
				Code("tmux_failed").
				With("operation", "kill_session").
				Wrap(killErr)
		}

		out.LiveKilled = true
	}

	return nil
}

func (w *Workflow) prepareLiveDelete(
	ctx context.Context,
	name string,
	force bool,
	out *DeleteOutcome,
) (liveSessionTarget, error) {
	sess, err := w.server.FindSession(ctx, name)
	if err != nil {
		if isAbsentSession(err) {
			return liveSessionTarget{session: gotmux.Session{}, serverPID: 0}, nil
		}

		return liveSessionTarget{}, classifySessionError(err)
	}

	probe, err := w.server.Probe(ctx)
	if err != nil || probe.Identity.PID <= 0 {
		return liveSessionTarget{}, oops.In("session").
			Code("tmux_failed").
			With("operation", "identify_server").
			Wrap(errors.Join(err, ErrSessionReplaced))
	}

	target := liveSessionTarget{session: sess, serverPID: probe.Identity.PID}

	out.LivePresent = true
	out.LiveSessionID = string(sess.ID())

	if force {
		return target, nil
	}

	info, err := sess.Info(ctx)
	if err != nil {
		return liveSessionTarget{}, oops.In("session").
			Code("tmux_failed").
			With("operation", "inspect_session").
			Wrap(err)
	}

	if info.Attached > 0 {
		return liveSessionTarget{}, oops.In("session").
			Code("session_attached").
			Wrapf(ErrSessionAttached, "session %q is attached", name)
	}

	return target, nil
}

func (w *Workflow) prepareRequiredLiveTarget(
	ctx context.Context,
	name string, expectedSessionID string,
) (liveSessionTarget, error) {
	sess, err := w.server.FindSession(ctx, name)
	if err != nil {
		return liveSessionTarget{}, classifySessionError(err)
	}

	probe, err := w.server.Probe(ctx)
	if err != nil || probe.Identity.PID <= 0 {
		return liveSessionTarget{}, oops.In("session").
			Code("tmux_failed").
			With("operation", "identify_server").
			Wrap(errors.Join(err, ErrSessionReplaced))
	}

	if expectedSessionID != "" && string(sess.ID()) != expectedSessionID {
		return liveSessionTarget{}, oops.In("session").
			Code("target_replaced").
			With("operation", "preflight_session").
			Wrap(ErrSessionReplaced)
	}

	return liveSessionTarget{session: sess, serverPID: probe.Identity.PID}, nil
}

func planSavedDelete(
	ctx context.Context,
	repo *store.Repository,
	name string, endpointScope string,
	out *DeleteOutcome,
) ([]deleteStep, error) {
	if repo == nil {
		return nil, nil
	}

	catalog, err := repo.SettleAbandonedAttempts(ctx)
	if err != nil {
		return nil, oops.In("session").
			Code("repository_unavailable").
			With("operation", "inspect_repository").
			Wrap(err)
	}

	if _, pending := pendingAttempt(catalog); pending {
		return nil, oops.In("session").
			Code("recovery_required").
			With("operation", "preflight_repository").
			Wrapf(store.ErrRecoveryRequired, "a save attempt is still pending")
	}

	if catalog.Current == "" {
		return nil, nil
	}

	manifest, err := repo.Read(ctx, catalog.Current)
	if err != nil {
		return nil, oops.In("session").
			Code("repository_unavailable").
			With("operation", "read_generation").
			Wrap(err)
	}

	sessionIDs := manifestSessionIDs(manifest, name)
	if len(sessionIDs) == 0 {
		return nil, nil
	}

	if manifest.Source.EndpointScope == "" {
		out.SavedFound = true

		return nil, savedSessionScopeConflict(name, "preflight_saved_delete")
	}

	if manifest.Source.EndpointScope != endpointScope {
		return nil, nil
	}

	out.SavedFound = true

	if barrier := generationBarrier(catalog, catalog.Current); barrier != "" {
		out.PreservedGenerations = append(out.PreservedGenerations, catalog.Current)

		return nil, oops.In("session").
			Code("saved_generations_protected").
			With("operation", "preflight_saved_delete").
			With("barrier", barrier).
			Wrapf(ErrSavedGenerationsProtected, "saved generation containing session %q is protected", name)
	}

	return []deleteStep{{Generation: catalog.Current, SessionIDs: sessionIDs}}, nil
}

func applySavedDelete(
	ctx context.Context,
	repo *store.Repository,
	plan []deleteStep,
	out *DeleteOutcome,
) error {
	for _, step := range plan {
		rewriteID, err := newRewriteID()
		if err != nil {
			return oops.In("session").
				Code("rewrite_failed").
				With("operation", "generate_rewrite_id").
				Wrap(err)
		}

		result, err := repo.RemoveSessions(ctx, rewriteID, step.Generation, step.SessionIDs)
		if err != nil {
			if errors.Is(err, store.ErrRecoveryRequired) || errors.Is(err, store.ErrUncertain) {
				out.PendingRewrites = append(out.PendingRewrites, rewriteID)
			}

			if errors.Is(err, store.ErrUncertain) {
				return oops.In("session").
					Code("publication_uncertain").
					With("operation", "remove_sessions").
					With("rewrite_id", rewriteID).
					Wrap(err)
			}

			if errors.Is(err, store.ErrRecoveryRequired) {
				return oops.In("session").
					Code("recovery_required").
					With("operation", "remove_sessions").
					With("rewrite_id", rewriteID).
					Wrap(err)
			}

			return oops.In("session").
				Code("rewrite_failed").
				With("operation", "remove_sessions").
				Wrap(err)
		}

		out.SavedDeleted = true
		out.SavedGenerations++
		out.SavedSessions += len(result.Removed)
	}

	return nil
}

func closeLease(lease *tmuxserver.Lease) error {
	if lease == nil {
		return nil
	}

	if err := lease.Close(); err != nil {
		return oops.In("session").Code("lease_failed").With("operation", "close_lease").Wrap(err)
	}

	return nil
}

func (w *Workflow) acquireDeleteLease(ctx context.Context) (*tmuxserver.Lease, error) {
	if w.server == nil {
		return nil, oops.In("session").
			Code("endpoint_required").
			With("operation", "acquire_lease").
			Wrap(errServerRequired)
	}

	if w.leaseRoot == "" {
		return nil, oops.In("session").
			Code("lease_failed").
			With("operation", "acquire_lease").
			Wrap(tmuxserver.ErrLeaseRoot)
	}

	lease, err := tmuxserver.AcquireLease(ctx, w.leaseRoot, w.server.Endpoint().SocketPath)
	if err != nil {
		return nil, oops.In("session").
			Code("lease_failed").
			With("operation", "acquire_lease").
			Wrap(err)
	}

	return lease, nil
}

func (w *Workflow) revalidateLiveTarget(
	ctx context.Context,
	target liveSessionTarget,
	name string,
	livePresent bool,
) error {
	if !livePresent {
		return nil
	}

	probe, err := w.server.Probe(ctx)
	if err != nil {
		return oops.In("session").
			Code("tmux_failed").
			With("operation", "revalidate_server").
			Wrap(err)
	}

	if !sameLiveDeleteTarget(
		target.serverPID,
		probe.Identity.PID,
		target.session.ID(),
		target.session.ID(),
	) {
		return oops.In("session").
			Code("target_replaced").
			With("operation", "revalidate_server").
			Wrap(ErrSessionReplaced)
	}

	current, err := w.server.FindSession(ctx, name)
	if err != nil {
		if isAbsentSession(err) {
			return oops.In("session").
				Code("target_replaced").
				With("operation", "revalidate_session").
				Wrap(ErrSessionReplaced)
		}

		return classifySessionError(err)
	}

	if !sameLiveDeleteTarget(
		target.serverPID,
		probe.Identity.PID,
		target.session.ID(),
		current.ID(),
	) {
		return oops.In("session").
			Code("target_replaced").
			With("operation", "revalidate_session").
			Wrap(ErrSessionReplaced)
	}

	return nil
}

func sameLiveDeleteTarget(
	initialServerPID int, currentServerPID int,
	initialSessionID gotmux.SessionID, currentSessionID gotmux.SessionID,
) bool {
	return initialServerPID > 0 && initialServerPID == currentServerPID &&
		initialSessionID != "" && initialSessionID == currentSessionID
}

func revalidateSavedDeletions(
	ctx context.Context,
	repo *store.Repository,
	name string,
	endpointScope string,
) error {
	if repo == nil {
		return nil
	}

	catalogAfter, catErr := repo.ReadCatalog(ctx)
	if catErr != nil {
		return oops.In("session").
			Code("repository_unavailable").
			With("operation", "revalidate_catalog").
			Wrap(catErr)
	}

	if catalogAfter.Current == "" {
		return nil
	}

	manifest, readErr := repo.Read(ctx, catalogAfter.Current)
	if readErr != nil {
		return oops.In("session").
			Code("repository_unavailable").
			With("operation", "revalidate_generation").
			Wrap(readErr)
	}

	if len(manifestSessionIDs(manifest, name)) == 0 {
		return nil
	}

	if manifest.Source.EndpointScope == "" {
		return savedSessionScopeConflict(name, "revalidate_saved_delete")
	}

	if manifest.Source.EndpointScope == endpointScope {
		return oops.In("session").
			Code("saved_generations_protected").
			Wrapf(
				ErrSavedGenerationsProtected,
				"current saved generation still contains session %q after concurrent publication",
				name,
			)
	}

	return nil
}

func savedSessionScopeConflict(name string, operation string) error {
	if name == "" {
		return oops.In("session").
			Code("saved_session_scope_conflict").
			With("operation", operation).
			Wrap(ErrSavedSessionScopeConflict)
	}

	return oops.In("session").
		Code("saved_session_scope_conflict").
		With("operation", operation).
		Wrapf(ErrSavedSessionScopeConflict, "saved session %q has no endpoint scope", name)
}

func revalidateLiveNotAttached(
	ctx context.Context,
	live gotmux.Session,
	force bool, livePresent bool,
) error {
	if !livePresent || force {
		return nil
	}

	liveInfo, infoErr := live.Info(ctx)
	if infoErr != nil {
		return oops.In("session").
			Code("tmux_failed").
			With("operation", "inspect_session").
			Wrap(infoErr)
	}

	if liveInfo.Attached > 0 {
		return oops.In("session").Code("session_attached").Wrap(ErrSessionAttached)
	}

	return nil
}

func (w *Workflow) deleteHistory(ctx context.Context, name string) error {
	ident, ok := w.localIdentity(name)
	if !ok {
		return nil
	}

	_, err := w.history.Update(ctx, func(st *State) {
		st.DeleteSession(ident)
	})

	return err
}

func manifestSessionIDs(manifest model.Manifest, name string) []string {
	var ids []string

	for _, stored := range manifest.Sessions {
		if string(stored.Name) == name {
			ids = append(ids, stored.ID)
		}
	}

	return ids
}

func generationBarrier(catalog store.Catalog, generation string) string {
	for _, operation := range catalog.Operations {
		if operation.State == catalogOperationActive && operation.Source == generation {
			return barrierOperationPin
		}
	}

	for _, rewrite := range catalog.Rewrites {
		if rewrite.State == catalogRewritePending && rewrite.Source == generation {
			return barrierPendingRewrite
		}
	}

	return ""
}

func pendingAttempt(catalog store.Catalog) (store.Attempt, bool) {
	for _, attempt := range catalog.Attempts {
		if attempt.State == catalogAttemptPending {
			return attempt, true
		}
	}

	return store.Attempt{ID: "", Sequence: 0, State: "", Reason: "", ManifestSHA256: ""}, false
}

func newRewriteID() (string, error) {
	value := make([]byte, rewriteIDBytes)
	if _, err := rand.Read(value); err != nil {
		return "", oops.In("session").
			Code("rewrite_failed").
			With("operation", "generate_rewrite_id").
			Wrap(err)
	}

	return hex.EncodeToString(value), nil
}
