//go:build linux || darwin

package session

import (
	"context"
	"errors"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
)

type RenameRequest struct {
	Session NamedSession
	NewName string
}

// KillRequest refuses to kill an attached session unless Force is set.
type KillRequest struct {
	Session NamedSession
	Force   bool
}

func (w *Workflow) Rename(ctx context.Context, req RenameRequest) (RenameOutcome, error) {
	oldName, newName := req.Session.Name, req.NewName
	expectedSessionID := req.Session.ExpectedID

	out := RenameOutcome{
		PreviousName:   oldName,
		Name:           newName,
		Renamed:        false,
		HistoryUpdated: false,
	}

	if err := validateSessionName(newName); err != nil {
		return out, oops.In("session").Code("invalid_argument").Wrap(err)
	}

	if w.server == nil {
		return out, oops.In("session").Code("endpoint_required").Wrap(errServerRequired)
	}

	ctx = withSessionLog(ctx, oldName, expectedSessionID)

	var target liveSessionTarget

	if expectedSessionID != "" {
		var targetErr error

		target, targetErr = w.prepareRequiredLiveTarget(ctx, oldName, expectedSessionID)
		if targetErr != nil {
			return out, w.fail(ctx, "rename", targetErr)
		}
	}

	exists, err := w.sessionExists(ctx, newName)
	if err != nil {
		return out, w.fail(ctx, "rename", err)
	}

	if exists {
		return out, w.fail(
			ctx,
			"rename",
			oops.In("session").
				Code("already_exists").
				Wrapf(ErrSessionAlreadyExists, "session %q already exists", newName),
		)
	}

	if expectedSessionID == "" {
		target, err = w.prepareRequiredLiveTarget(ctx, oldName, "")
		if err != nil {
			return out, w.fail(ctx, "rename", err)
		}
	}

	if err := w.revalidateLiveTarget(ctx, target, oldName, true); err != nil {
		return out, w.fail(ctx, "rename", err)
	}

	if err := target.session.Rename(ctx, newName); err != nil {
		return out, w.fail(
			ctx,
			"rename",
			oops.In("session").Code("tmux_failed").With("operation", "rename_session").Wrap(err),
		)
	}

	if err := w.renameHistory(ctx, oldName, newName); err != nil {
		var historyErr error

		out.Renamed, historyErr = undoRename(ctx, target, oldName, err)

		return out, w.fail(ctx, "rename", historyErr)
	}

	out.Renamed = true

	out.HistoryUpdated = true

	zerolog.Ctx(ctx).Info().
		Str("component", "session").
		Str("operation", "rename").
		Str("status", "ok").
		Func(sessionLogFields(withSessionLog(ctx, newName, string(target.session.ID())))).
		Str("previous_name", oldName).
		Msg("session renamed")

	return out, nil
}

func undoRename(
	ctx context.Context,
	target liveSessionTarget,
	oldName string,
	historyErr error,
) (bool, error) {
	err := oops.In("session").
		Code("history_failed").
		With("operation", "rename_history").
		Wrap(historyErr)

	// With the old name restored, retrying the same rename can still migrate the history.
	if undoErr := target.session.Rename(context.WithoutCancel(ctx), oldName); undoErr != nil {
		return true, errors.Join(err, oops.In("session").
			Code("tmux_failed").
			With("operation", "undo_rename_session").
			Wrap(undoErr))
	}

	return false, err
}

func (w *Workflow) renameHistory(ctx context.Context, oldName string, newName string) error {
	oldIdent, ok := w.localIdentity(oldName)
	if !ok {
		return nil
	}

	newIdent, ok := w.localIdentity(newName)
	if !ok {
		return nil
	}

	_, err := w.history.Update(ctx, func(st *State) {
		st.RenameSession(oldIdent, newIdent)
	})

	return err
}

func (w *Workflow) Kill(ctx context.Context, req KillRequest) error {
	name, expectedSessionID, force := req.Session.Name, req.Session.ExpectedID, req.Force

	if w.server == nil {
		return oops.In("session").Code("endpoint_required").Wrap(errServerRequired)
	}

	ctx = withSessionLog(ctx, name, expectedSessionID)

	target, err := w.prepareRequiredLiveTarget(ctx, name, expectedSessionID)
	if err != nil {
		return w.fail(ctx, "kill", err)
	}

	ctx = withSessionLogID(ctx, string(target.session.ID()))

	if err := w.revalidateLiveTarget(ctx, target, name, true); err != nil {
		return w.fail(ctx, "kill", err)
	}

	if err := revalidateLiveNotAttached(ctx, target.session, force, true); err != nil {
		return w.fail(ctx, "kill", err)
	}

	if err := target.session.Kill(ctx); err != nil {
		return w.fail(
			ctx,
			"kill",
			oops.In("session").Code("tmux_failed").With("operation", "kill_session").Wrap(err),
		)
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "session").
		Str("operation", "kill").
		Str("status", "ok").
		Func(sessionLogFields(ctx)).
		Msg("session killed")

	return nil
}
