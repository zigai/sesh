//go:build linux || darwin

package agents

import (
	"context"

	gotmux "github.com/zigai/gotmux/tmux"
)

// NewNavigatorWithController lets external tests drive navigation through a fake tmux.
func NewNavigatorWithController(fake controller, source SessionSource) *Navigator {
	return &Navigator{controller: fake, source: source}
}

// BeginFocusWithController is BeginFocus for a navigator that drives a fake tmux.
func BeginFocusWithController(
	ctx context.Context,
	fake controller,
	source SessionSource,
	focus FocusTarget,
) *PendingFocus {
	return beginFocus(ctx, NewNavigatorWithController(fake, source), nil, focus)
}

// RemoveFocusHooks lets external tests run the focus hook cleanup against a fake tmux.
func RemoveFocusHooks(ctx context.Context, server *gotmux.Server) {
	(&focusWatcher{server: server}).removeHooks(ctx)
}
