//go:build linux || darwin

package agents

import "context"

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
