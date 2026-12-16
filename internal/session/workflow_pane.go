//go:build linux || darwin

package session

import (
	"context"
	"errors"
	"strings"
	"unicode"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"
)

var ErrInvalidWindowName = errors.New("window name must be non-empty without control characters")

type ClosePaneOutcome struct {
	WindowID string
	PaneID   string
	Closed   bool
}

// RenameWindowRequest renames the window holding PaneID, which must belong to Session.
type RenameWindowRequest struct {
	Session Session
	PaneID  string
	Name    string
}

type RenameWindowOutcome struct {
	WindowID     string
	PreviousName string
	Name         string
}

// ClosePane refuses to close the last pane of an attached session unless force is set.
func (w *Workflow) ClosePane(
	ctx context.Context,
	target Session,
	paneID string,
	force bool,
) (ClosePaneOutcome, error) {
	out := ClosePaneOutcome{WindowID: "", PaneID: paneID, Closed: false}

	if w.server == nil {
		return out, oops.In("session").Code("endpoint_required").Wrap(errServerRequired)
	}

	if !gotmux.PaneID(paneID).Valid() {
		return out, oops.In("session").Code("invalid_argument").Wrap(ErrWindowChanged)
	}

	ctx = withSessionLog(ctx, target.Name, target.ID)

	live, err := w.prepareRequiredLiveTarget(ctx, target.Name, target.ID)
	if err != nil {
		return out, w.fail(ctx, "close_pane", err)
	}

	pane, err := w.server.Pane(ctx, gotmux.PaneID(paneID))
	if err != nil {
		return out, w.fail(
			ctx,
			"close_pane",
			oops.In("session").Code("not_found").With("operation", "close_pane").Wrap(err),
		)
	}

	paneInfo, err := pane.Info(ctx)
	if err != nil {
		return out, w.fail(
			ctx,
			"close_pane",
			oops.In("session").Code("tmux_failed").With("operation", "close_pane").Wrap(err),
		)
	}

	out.WindowID = string(paneInfo.WindowID)

	if sid, ok := paneInfo.SessionID.Get(); !ok || sid != live.session.ID() {
		return out, w.fail(
			ctx,
			"close_pane",
			oops.In("session").Code("target_changed").Wrap(ErrWindowChanged),
		)
	}

	if !force {
		lastInSession, err := isLastPaneInSession(ctx, live.session, pane)
		if err != nil {
			return out, w.fail(ctx, "close_pane", err)
		}

		if lastInSession {
			if err := revalidateLiveNotAttached(ctx, live.session, false, true); err != nil {
				return out, w.fail(ctx, "close_pane", err)
			}
		}
	}

	if err := pane.Kill(ctx); err != nil {
		return out, w.fail(
			ctx,
			"close_pane",
			oops.In("session").Code("tmux_failed").With("operation", "kill_pane").Wrap(err),
		)
	}

	out.Closed = true

	zerolog.Ctx(ctx).Info().
		Str("component", "session").
		Str("operation", "close_pane").
		Str("status", "ok").
		Func(sessionLogFields(ctx)).
		Str("window_id", out.WindowID).
		Str("pane_id", paneID).
		Msg("pane closed")

	return out, nil
}

func (w *Workflow) RenameWindow(
	ctx context.Context,
	req RenameWindowRequest,
) (RenameWindowOutcome, error) {
	target, paneID, name := req.Session, req.PaneID, req.Name
	out := RenameWindowOutcome{WindowID: "", PreviousName: "", Name: name}

	if err := validateWindowName(name); err != nil {
		return out, oops.In("session").Code("invalid_argument").Wrap(err)
	}

	if w.server == nil {
		return out, oops.In("session").Code("endpoint_required").Wrap(errServerRequired)
	}

	if !gotmux.PaneID(paneID).Valid() {
		return out, oops.In("session").Code("invalid_argument").Wrap(ErrWindowChanged)
	}

	ctx = withSessionLog(ctx, target.Name, target.ID)

	live, err := w.prepareRequiredLiveTarget(ctx, target.Name, target.ID)
	if err != nil {
		return out, w.fail(ctx, "rename_window", err)
	}

	pane, err := w.server.Pane(ctx, gotmux.PaneID(paneID))
	if err != nil {
		return out, w.fail(
			ctx,
			"rename_window",
			oops.In("session").Code("not_found").With("operation", "rename_window").Wrap(err),
		)
	}

	paneInfo, err := pane.Info(ctx)
	if err != nil {
		return out, w.fail(
			ctx,
			"rename_window",
			oops.In("session").Code("tmux_failed").With("operation", "rename_window").Wrap(err),
		)
	}

	if sid, ok := paneInfo.SessionID.Get(); !ok || sid != live.session.ID() {
		return out, w.fail(
			ctx,
			"rename_window",
			oops.In("session").Code("target_changed").Wrap(ErrWindowChanged),
		)
	}

	window, err := pane.Window(ctx)
	if err != nil {
		return out, w.fail(
			ctx,
			"rename_window",
			oops.In("session").Code("tmux_failed").With("operation", "rename_window").Wrap(err),
		)
	}

	windowInfo, err := window.Info(ctx)
	if err != nil {
		return out, w.fail(
			ctx,
			"rename_window",
			oops.In("session").Code("tmux_failed").With("operation", "rename_window").Wrap(err),
		)
	}

	out.WindowID = string(window.ID())
	out.PreviousName = windowInfo.Name

	if err := window.Rename(ctx, name); err != nil {
		return out, w.fail(
			ctx,
			"rename_window",
			oops.In("session").Code("tmux_failed").With("operation", "rename_window").Wrap(err),
		)
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "session").
		Str("operation", "rename_window").
		Str("status", "ok").
		Func(sessionLogFields(ctx)).
		Str("window_id", out.WindowID).
		Str("previous_name", out.PreviousName).
		Str("name", name).
		Msg("window renamed")

	return out, nil
}

func isLastPaneInSession(
	ctx context.Context,
	sess gotmux.Session,
	pane gotmux.Pane,
) (bool, error) {
	windows, err := sess.Windows(ctx)
	if err != nil {
		return false, oops.In("session").
			Code("tmux_failed").
			With("operation", "list_windows").
			Wrap(err)
	}

	if len(windows) > 1 {
		return false, nil
	}

	window, err := pane.Window(ctx)
	if err != nil {
		return false, oops.In("session").
			Code("tmux_failed").
			With("operation", "pane_window").
			Wrap(err)
	}

	panes, err := window.Panes(ctx)
	if err != nil {
		return false, oops.In("session").
			Code("tmux_failed").
			With("operation", "list_panes").
			Wrap(err)
	}

	return len(panes) <= 1, nil
}

func validateWindowName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ErrInvalidWindowName
	}

	for _, r := range name {
		if unicode.IsControl(r) {
			return ErrInvalidWindowName
		}
	}

	return nil
}
