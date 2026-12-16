//go:build linux || darwin

package agents

import (
	"context"
	"errors"
	"maps"
	"sync"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/zigai/aht/v2/pkg/aht"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/logging"
)

type TrackerOptions struct {
	Palette            map[string]string
	ActiveBypass       bool
	ClearFailedOnVisit bool
}

type snapshotPane struct {
	windowID string
	activity string
}

type Tracker struct {
	//exhaustruct:optional
	mu   sync.Mutex
	tmux StyleController
	opts TrackerOptions

	paneActivity    map[string]string
	paneUnread      map[string]bool
	paneFailed      map[string]bool
	paneWindow      map[string]string
	windowStyles    map[string]string
	windowWasActive map[string]bool
	queryEpisode    logging.Episode

	lastSnap        map[string]snapshotPane
	hasSnapshot     bool
	hadUnmatched    bool
	lastQueryFailed bool
}

func DefaultTrackerOptions() TrackerOptions {
	palette := make(map[string]string, len(DefaultPalette))
	maps.Copy(palette, DefaultPalette)

	return TrackerOptions{
		Palette:            palette,
		ActiveBypass:       true,
		ClearFailedOnVisit: true,
	}
}

func NewTracker(tmux StyleController, opts TrackerOptions) *Tracker {
	return &Tracker{
		tmux:            tmux,
		opts:            opts,
		paneActivity:    make(map[string]string),
		paneUnread:      make(map[string]bool),
		paneFailed:      make(map[string]bool),
		paneWindow:      make(map[string]string),
		windowStyles:    make(map[string]string),
		windowWasActive: make(map[string]bool),
		queryEpisode:    logging.Episode{},
		lastSnap:        nil,
		hasSnapshot:     false,
		hadUnmatched:    false,
		lastQueryFailed: false,
	}
}

func (t *Tracker) HandleSnapshot(ctx context.Context, sessions []aht.Session) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	currentSnap := buildSnapshotPanes(sessions)
	if t.canSkipTmuxQuery(currentSnap) {
		return nil
	}

	activePanes, err := t.tmux.ActivePanes(ctx)
	if t.queryEpisode.Observe(err) {
		logQueryEpisode(ctx, err)
	}

	if err != nil {
		t.lastQueryFailed = true

		return nil
	}

	t.lastQueryFailed = false
	t.clearActiveUnread(activePanes)
	t.clearActiveFailed(activePanes)
	livePanes, unmatched := t.reconcileSnapshotSessions(sessions, activePanes)
	t.cleanupDeadPanes(livePanes)

	if err := t.reconcileWindows(ctx, activePanes); err != nil {
		t.hasSnapshot = false

		return oops.In("agents").
			Code("style_reconcile_failed").
			With("operation", "handle_snapshot").
			Wrap(err)
	}

	t.lastSnap = currentSnap
	t.hadUnmatched = unmatched
	t.hasSnapshot = true

	return nil
}

func (t *Tracker) ReconcileFocus(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.needsFocusReconcile() {
		return nil
	}

	activePanes, err := t.tmux.ActivePanes(ctx)
	if t.queryEpisode.Observe(err) {
		logQueryEpisode(ctx, err)
	}

	if err != nil {
		t.lastQueryFailed = true

		return nil
	}

	t.lastQueryFailed = false
	t.clearActiveUnread(activePanes)
	t.clearActiveFailed(activePanes)

	if err := t.reconcileWindows(ctx, activePanes); err != nil {
		t.hasSnapshot = false

		return oops.In("agents").
			Code("style_reconcile_failed").
			With("operation", "reconcile_focus").
			Wrap(err)
	}

	return nil
}

func (t *Tracker) ClearAll(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	err := t.tmux.ClearOwned(ctx)
	if err != nil {
		return oops.In("agents").Code("clear_styles").With("operation", "clear_all").Wrap(err)
	}

	clear(t.windowStyles)
	clear(t.windowWasActive)
	clear(t.lastSnap)
	t.hasSnapshot = false

	return nil
}

func (t *Tracker) WindowStyle(windowID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.windowStyles[windowID]
}

func (t *Tracker) PaneUnread(paneID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.paneUnread[paneID]
}

func (t *Tracker) PaneFailed(paneID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.paneFailed[paneID]
}

func (t *Tracker) needsFocusReconcile() bool {
	if len(t.windowStyles) > 0 {
		return true
	}

	for _, unread := range t.paneUnread {
		if unread {
			return true
		}
	}

	if t.opts.ClearFailedOnVisit {
		for _, failed := range t.paneFailed {
			if failed {
				return true
			}
		}
	}

	return false
}

func (t *Tracker) canSkipTmuxQuery(currentSnap map[string]snapshotPane) bool {
	if !t.hasSnapshot || t.lastQueryFailed || t.hadUnmatched || len(t.windowStyles) > 0 {
		return false
	}

	for _, unread := range t.paneUnread {
		if unread {
			return false
		}
	}

	for _, failed := range t.paneFailed {
		if failed {
			return false
		}
	}

	for _, pane := range currentSnap {
		if pane.activity == string(aht.ActivityWaiting) ||
			pane.activity == string(aht.ActivityFailed) {
			return false
		}
	}

	return maps.Equal(t.lastSnap, currentSnap)
}

func buildSnapshotPanes(sessions []aht.Session) map[string]snapshotPane {
	snap := make(map[string]snapshotPane, len(sessions))

	for _, session := range sessions {
		if session.Presence() != aht.PresenceLive || session.Location.Kind != aht.MultiplexerTmux ||
			session.Location.PaneID == "" {
			continue
		}

		if nonInteractiveAgent(session) {
			continue
		}

		activity := string(aht.ActivityIdle)
		if act := session.Activity(); act != nil && *act != "" {
			activity = string(*act)
		}

		snap[session.Location.PaneID] = snapshotPane{
			windowID: session.Location.WindowID,
			activity: activity,
		}
	}

	return snap
}

func (t *Tracker) clearActiveUnread(activePanes map[string]ActivePane) {
	for paneID, unread := range t.paneUnread {
		if !unread {
			continue
		}

		pane, exists := activePanes[paneID]
		if !exists {
			delete(t.paneUnread, paneID)

			continue
		}

		windowID := pane.WindowID
		if windowID == "" {
			windowID = t.paneWindow[paneID]
		}

		if windowID != "" && isWindowActive(windowID, activePanes) {
			t.paneUnread[paneID] = false
		}
	}
}

func (t *Tracker) clearActiveFailed(activePanes map[string]ActivePane) {
	if !t.opts.ClearFailedOnVisit {
		return
	}

	for paneID, failed := range t.paneFailed {
		if !failed {
			continue
		}

		pane, exists := activePanes[paneID]
		if !exists {
			delete(t.paneFailed, paneID)

			continue
		}

		windowID := pane.WindowID
		if windowID == "" {
			windowID = t.paneWindow[paneID]
		}

		if windowID != "" && isWindowActive(windowID, activePanes) {
			t.paneFailed[paneID] = false
		}
	}
}

func (t *Tracker) reconcileSnapshotSessions(
	sessions []aht.Session,
	activePanes map[string]ActivePane,
) (map[string]bool, bool) {
	livePanes := make(map[string]bool, len(sessions))
	unmatched := false

	for _, session := range sessions {
		if session.Presence() != aht.PresenceLive || session.Location.Kind != aht.MultiplexerTmux ||
			session.Location.PaneID == "" {
			continue
		}

		if nonInteractiveAgent(session) {
			continue
		}

		paneID := session.Location.PaneID

		pane, paneExists := activePanes[paneID]
		if !paneExists {
			unmatched = true

			continue
		}

		windowID := pane.WindowID
		if windowID == "" {
			windowID = session.Location.WindowID
		}

		if windowID == "" {
			unmatched = true

			continue
		}

		livePanes[paneID] = true
		t.paneWindow[paneID] = windowID

		activity := string(aht.ActivityIdle)
		if act := session.Activity(); act != nil && *act != "" {
			activity = string(*act)
		}

		t.reconcilePaneActivity(paneID, windowID, activity, activePanes)
	}

	return livePanes, unmatched
}

func (t *Tracker) reconcilePaneActivity(
	paneID string, windowID string,
	currentActivity string,
	activePanes map[string]ActivePane,
) {
	previousActivity, hadPrevious := t.paneActivity[paneID]

	if hadPrevious {
		switch {
		case currentActivity == string(aht.ActivityRunning):
			t.paneUnread[paneID] = false
			t.paneFailed[paneID] = false
		case (previousActivity == string(aht.ActivityRunning) ||
			previousActivity == string(aht.ActivityWaiting)) &&
			currentActivity == string(aht.ActivityIdle):
			t.paneUnread[paneID] = !t.opts.ActiveBypass || !isWindowActive(windowID, activePanes)
		case currentActivity == string(aht.ActivityFailed):
			t.paneUnread[paneID] = false
			t.paneFailed[paneID] = !t.opts.ActiveBypass || !isWindowActive(windowID, activePanes)
		case currentActivity == string(aht.ActivityWaiting),
			currentActivity == string(aht.ActivityInterrupted):
			t.paneUnread[paneID] = false
			t.paneFailed[paneID] = false
		}
	} else if currentActivity == string(aht.ActivityFailed) {
		t.paneFailed[paneID] = !t.opts.ActiveBypass || !isWindowActive(windowID, activePanes)
	}

	t.paneActivity[paneID] = currentActivity
}

func (t *Tracker) cleanupDeadPanes(livePanes map[string]bool) {
	for paneID := range t.paneWindow {
		if livePanes[paneID] {
			continue
		}

		delete(t.paneActivity, paneID)
		delete(t.paneUnread, paneID)
		delete(t.paneFailed, paneID)
		delete(t.paneWindow, paneID)
	}
}

func (t *Tracker) reconcileWindows(ctx context.Context, activePanes map[string]ActivePane) error {
	var failures []error

	windowPanes := make(map[string][]string)

	for paneID, windowID := range t.paneWindow {
		windowPanes[windowID] = append(windowPanes[windowID], paneID)
	}

	for windowID, panes := range windowPanes {
		if err := t.reconcileSingleWindow(ctx, windowID, panes, activePanes); err != nil {
			failures = append(failures, err)
		}
	}

	for windowID := range t.windowStyles {
		if _, exists := windowPanes[windowID]; exists {
			continue
		}

		if err := t.tmux.ClearWindowStyle(ctx, windowID); err != nil {
			if !errors.Is(err, gotmux.ErrNotFound) {
				failures = append(failures, err)

				continue
			}
		}

		delete(t.windowStyles, windowID)
		delete(t.windowWasActive, windowID)
	}

	return errors.Join(failures...)
}

func (t *Tracker) reconcileSingleWindow(
	ctx context.Context,
	windowID string,
	panes []string,
	activePanes map[string]ActivePane,
) error {
	highestState := StateNormal

	for _, paneID := range panes {
		state := t.resolvePaneState(paneID)
		if state.Priority() > highestState.Priority() {
			highestState = state
		}
	}

	active := isWindowActive(windowID, activePanes)
	reapply := t.windowWasActive[windowID] && !active

	t.windowWasActive[windowID] = active

	if highestState != StateNormal {
		return t.applyTargetStyle(ctx, windowID, StyleFor(t.opts.Palette, highestState), reapply)
	}

	return t.clearTargetStyle(ctx, windowID)
}

func (t *Tracker) applyTargetStyle(
	ctx context.Context,
	windowID string,
	targetStyle string,
	reapply bool,
) error {
	if !reapply && t.windowStyles[windowID] == targetStyle {
		return nil
	}

	if err := t.tmux.SetWindowStyle(ctx, windowID, targetStyle); err != nil {
		if errors.Is(err, gotmux.ErrNotFound) {
			delete(t.windowStyles, windowID)
			delete(t.windowWasActive, windowID)

			return nil
		}

		return oops.In("agents").
			Code("style_update_failed").
			With("operation", "set_window_style").
			Wrap(err)
	}

	t.windowStyles[windowID] = targetStyle

	return nil
}

func (t *Tracker) clearTargetStyle(ctx context.Context, windowID string) error {
	if t.windowStyles[windowID] == "" {
		return nil
	}

	if err := t.tmux.ClearWindowStyle(ctx, windowID); err != nil {
		if errors.Is(err, gotmux.ErrNotFound) {
			delete(t.windowStyles, windowID)
			delete(t.windowWasActive, windowID)

			return nil
		}

		return oops.In("agents").
			Code("style_update_failed").
			With("operation", "clear_window_style").
			Wrap(err)
	}

	delete(t.windowStyles, windowID)

	return nil
}

func (t *Tracker) resolvePaneState(paneID string) State {
	activity := t.paneActivity[paneID]

	switch activity {
	case string(aht.ActivityWaiting):
		return StateWaiting
	case string(aht.ActivityFailed):
		if t.paneFailed[paneID] {
			return StateFailed
		}

		return StateNormal
	case string(aht.ActivityRunning),
		string(aht.ActivityIdle),
		string(aht.ActivityInterrupted),
		string(aht.ActivityUnknown):
		if t.paneUnread[paneID] {
			return StateUnread
		}

		return StateNormal
	default:
		if t.paneUnread[paneID] {
			return StateUnread
		}

		return StateNormal
	}
}

func isWindowActive(windowID string, activePanes map[string]ActivePane) bool {
	for _, pane := range activePanes {
		if pane.WindowID == windowID && pane.WindowActive {
			return true
		}
	}

	return false
}

func logQueryEpisode(ctx context.Context, err error) {
	if err == nil {
		zerolog.Ctx(ctx).Info().Str("component", "agents").Str("operation", "handle_snapshot").
			Str("status", "recovered").Msg("agent status cycles resumed")

		return
	}

	zerolog.Ctx(ctx).Warn().Str("component", "agents").Str("operation", "handle_snapshot").
		Str("status", "skipped").Str("reason", "tmux_query_failed").Func(logging.Cause(err)).
		Msg("agent status cycles skipped until tmux answers")
}
