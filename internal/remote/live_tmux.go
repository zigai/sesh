//go:build linux || darwin

package remote

import (
	"context"
	"errors"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/session"
)

// LiveServer is the peer's tmux server as seen by a remote attachment.
type LiveServer interface {
	Sessions(ctx context.Context) ([]session.Session, error)
	// PaneSession returns the ID of the session that owns paneID.
	PaneSession(ctx context.Context, paneID string) (string, error)
	// Attach hands streams to the session named by record.Target, selecting
	// its pane first when one is named. It refuses a different server
	// incarnation (ErrTargetChanged) and an origin terminal bound to another
	// attachment (ErrCapabilityMismatch). Once it starts binding the terminal,
	// it tries on return to clear the binding only while it still names this
	// attachment, and reports a failed cleanup in its error.
	Attach(ctx context.Context, record StoredCapability, streams AttachStreams) error
}

type GotmuxLiveServer struct {
	server *gotmux.Server
}

func NewGotmuxLiveServer(server *gotmux.Server) *GotmuxLiveServer {
	return &GotmuxLiveServer{server: server}
}

func (live *GotmuxLiveServer) Sessions(ctx context.Context) ([]session.Session, error) {
	if live == nil || live.server == nil {
		return nil, oops.In("remote").
			Code("remote_tmux_failed").
			With("operation", "sessions").
			Wrap(ErrIncompleteDependencies)
	}

	sessions, err := session.ListLive(ctx, live.server, "")
	if err != nil {
		return nil, oops.In("remote").
			Code("remote_tmux_failed").
			With("operation", "sessions").
			Wrap(err)
	}

	return sessions, nil
}

func (live *GotmuxLiveServer) PaneSession(ctx context.Context, paneID string) (string, error) {
	if live == nil || live.server == nil {
		return "", oops.In("remote").
			Code("remote_tmux_failed").
			With("operation", "pane_session").
			Wrap(ErrIncompleteDependencies)
	}

	pane, err := live.server.Pane(ctx, gotmux.PaneID(paneID))
	if err != nil {
		return "", oops.In("remote").
			Code("remote_tmux_failed").
			With("operation", "pane_session").
			Wrap(err)
	}

	info, err := pane.Info(ctx)
	if err != nil {
		return "", oops.In("remote").
			Code("remote_tmux_failed").
			With("operation", "pane_session").
			Wrap(err)
	}

	sessionID, present := info.SessionID.Get()
	if !present {
		return "", oops.In("remote").
			Code("remote_tmux_failed").
			With("operation", "pane_session").
			Wrap(ErrTargetChanged)
	}

	return string(sessionID), nil
}

func (live *GotmuxLiveServer) session(
	ctx context.Context,
	sessionID string,
) (gotmux.Session, error) {
	if live == nil || live.server == nil {
		return gotmux.Session{}, oops.In("remote").
			Code("remote_tmux_failed").
			With("operation", "find_session").
			Wrap(ErrIncompleteDependencies)
	}

	handle, err := live.server.Session(ctx, gotmux.SessionID(sessionID))
	if err != nil {
		if errors.Is(err, gotmux.ErrNotFound) {
			return gotmux.Session{}, oops.In("remote").
				Code("remote_tmux_failed").
				With("operation", "find_session").
				Wrap(errors.Join(ErrTargetChanged, err))
		}

		return gotmux.Session{}, oops.In("remote").
			Code("remote_tmux_failed").
			With("operation", "find_session").
			Wrap(err)
	}

	return handle, nil
}
