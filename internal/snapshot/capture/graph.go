package capture

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/snapshot/model"
)

// AllSessions selects every session in the view of tmux being captured, so a session closing after
// a caller listed it cannot fail the capture.
const AllSessions gotmux.SessionID = "*"

var (
	ErrChanged        = errors.New("tmux state changed during observation")
	ErrSelection      = errors.New("explicit session selection required")
	ErrUnsupported    = errors.New("state cannot be represented faithfully by published API")
	ErrProcessDeleted = errors.New("process executable or working directory was deleted")
	ErrAgentRegistry  = errors.New("agent registry could not be read")
)

type SessionNotFoundError struct {
	ID gotmux.SessionID
}

func (e *SessionNotFoundError) Error() string {
	return "no tmux session has ID " + string(e.ID)
}

func tiledGraph(
	snapshot gotmux.Snapshot,
	selected []gotmux.SessionID,
) (model.Manifest, int, error) {
	return tiledGraphSelected(snapshot, selected, false)
}

func tiledGraphSelected(
	snapshot gotmux.Snapshot,
	selected []gotmux.SessionID,
	skipUnsupported bool,
) (model.Manifest, int, error) {
	var m model.Manifest
	if snapshot.Consistency != gotmux.ConsistencyComplete {
		return m, 0, ErrChanged
	}

	wanted, err := closure(snapshot, selected, skipUnsupported)
	if err != nil {
		return m, 0, err
	}

	groups := make(map[string]int)

	for _, info := range snapshot.Sessions() {
		if !wanted[info.ID] {
			continue
		}

		session := model.Session{
			ID:               ref("s", string(info.ID)),
			Name:             model.Bytes(info.Name),
			Directory:        model.Bytes(info.Path),
			Group:            "",
			LastAttachedUnix: 0,
			Options:          nil,
			Environment:      nil,
		}
		if name, grouped := info.Group.Get(); grouped &&
			(!skipUnsupported || model.ValidSessionName(model.Bytes(name))) {
			index, found := groups[name]
			if !found {
				index = len(m.Groups)
				groups[name] = index
				m.Groups = append(
					m.Groups,
					model.Group{
						ID:      "g" + strconv.Itoa(index),
						Name:    model.Bytes(name),
						Members: nil,
					},
				)
			}

			m.Groups[index].Members = append(m.Groups[index].Members, session.ID)
			session.Group = m.Groups[index].ID
		}

		m.Sessions = append(m.Sessions, session)
	}

	return graphWindows(snapshot, wanted, m)
}

func graphWindows(
	snapshot gotmux.Snapshot,
	wanted map[gotmux.SessionID]bool,
	m model.Manifest,
) (model.Manifest, int, error) {
	windows := graphLinks(snapshot, wanted, &m)

	layouts, floating, err := graphLayouts(snapshot, windows, &m)
	if err != nil {
		return m, 0, err
	}

	for _, info := range snapshot.Panes() {
		if windows[info.WindowID] && !floating[ref("p", string(info.ID))] {
			m.Panes = append(m.Panes, paneObservation(info))
		}
	}

	for index := range m.Panes {
		m.Panes[index].Last = m.Panes[index].ID == layouts[m.Panes[index].Window].Last
	}

	for window, layout := range layouts {
		if len(layout.Floating) > 0 {
			retileWindowPanes(snapshot, m.Panes, window, layout)
		}
	}

	return m, len(floating), nil
}

func graphLinks(
	snapshot gotmux.Snapshot,
	wanted map[gotmux.SessionID]bool,
	m *model.Manifest,
) map[gotmux.WindowID]bool {
	windows := make(map[gotmux.WindowID]bool)

	for _, info := range snapshot.Links() {
		if !wanted[info.SessionID] {
			continue
		}

		windows[info.WindowID] = true
		m.Links = append(
			m.Links,
			model.Link{
				Session: ref("s", string(info.SessionID)),
				Window:  ref("w", string(info.WindowID)),
				Index:   info.Index,
				Active:  info.Active,
				Last:    strings.Contains(info.Flags, "-"),
				Flags:   model.Bytes(info.Flags),
			},
		)
	}

	return windows
}

func graphLayouts(
	snapshot gotmux.Snapshot,
	windows map[gotmux.WindowID]bool,
	m *model.Manifest,
) (map[string]tmuxserver.WindowLayout, map[string]bool, error) {
	panes := make(map[string]string)

	for _, info := range snapshot.Panes() {
		if windows[info.WindowID] {
			panes[string(info.ID)] = ref("p", string(info.ID))
		}
	}

	layouts := make(map[string]tmuxserver.WindowLayout)
	floating := make(map[string]bool)

	for _, info := range snapshot.Windows() {
		if !windows[info.ID] {
			continue
		}

		layout, err := tmuxserver.DecodeLayout(info.Layout, panes)
		if err != nil {
			return nil, nil, oops.In("snapshot.capture").
				Code("capture_unsupported").
				With("operation", "decode_layout", "domain", "S03", "reason", "layout_decode").
				Wrap(ErrUnsupported)
		}

		id := ref("w", string(info.ID))
		layouts[id] = layout

		for _, pane := range layout.Floating {
			floating[pane] = true
		}

		m.Windows = append(
			m.Windows,
			model.Window{
				ID:      id,
				Name:    model.Bytes(info.Name),
				Width:   info.Width,
				Height:  info.Height,
				Layout:  layout.Tiled,
				Zoomed:  info.Zoomed,
				Options: nil,
			},
		)
	}

	return layouts, floating, nil
}

func retileWindowPanes(
	snapshot gotmux.Snapshot,
	panes []model.Pane,
	window string,
	layout tmuxserver.WindowLayout,
) {
	base := -1

	for _, info := range snapshot.Panes() {
		if ref("w", string(info.WindowID)) == window && (base < 0 || info.Index < base) {
			base = info.Index
		}
	}

	var tiled []int

	for index := range panes {
		if panes[index].Window == window {
			tiled = append(tiled, index)
		}
	}

	slices.SortFunc(
		tiled,
		func(left, right int) int { return panes[left].Index - panes[right].Index },
	)

	active := false

	// tmux renumbers the tiled panes from the window base once its floating panes are gone.
	for rank, index := range tiled {
		panes[index].Index = base + rank
		active = active || panes[index].Active
	}

	if active {
		return
	}

	recent := layout.Recent
	if recent == "" {
		recent = firstLayoutPane(layout.Tiled)
	}

	for _, index := range tiled {
		panes[index].Active = panes[index].ID == recent
	}
}

func firstLayoutPane(node model.Layout) string {
	for node.Pane == "" && len(node.Children) > 0 {
		node = node.Children[0]
	}

	return node.Pane
}

func paneObservation(info gotmux.PaneInfo) model.Pane {
	mode, _ := info.Mode.Get()

	dead := info.Dead || info.PID <= 0

	launch := model.Launch{
		Executable:  nil,
		Arguments:   nil,
		Directory:   nil,
		Environment: nil,
		Birth:       nil,
		Recovery:    model.RecoveryUnverified,
		Reason:      "",
	}

	if dead {
		launch.Recovery = model.RecoveryNonrestartable
		launch.Reason = string(model.ReasonPaneDead)
	}

	return model.Pane{
		ID:     ref("p", string(info.ID)),
		Window: ref("w", string(info.WindowID)),
		Index:  info.Index,
		Title: model.Bytes(
			info.Title,
		),
		Directory: model.Bytes(info.CurrentPath),
		Width:     info.Width,
		Height:    info.Height,
		Left:      info.Left,
		Top:       info.Top,
		Active:    info.Active,
		Last:      false,
		Dead:      dead,
		Options:   nil,
		Terminal: model.Terminal{
			Artifact:  "",
			History:   info.HistorySize,
			Alternate: info.Alternate,
			CursorX:   info.CursorX,
			CursorY:   info.CursorY,
			Mode:      model.Bytes(mode),
		},
		Launch: launch,
	}
}

func ref(prefix string, id string) string { return prefix + id[1:] }

func resolveSelection(
	ctx context.Context,
	snapshot gotmux.Snapshot,
	selected []gotmux.SessionID,
) ([]gotmux.SessionID, bool) {
	if !slices.Contains(selected, AllSessions) {
		return selected, false
	}

	sessions := snapshot.Sessions()
	resolved := make([]gotmux.SessionID, 0, len(sessions))

	for _, info := range sessions {
		if tmuxserver.IsInternalSession(info.Name) {
			continue
		}

		if !model.ValidSessionName(model.Bytes(info.Name)) {
			zerolog.Ctx(ctx).
				Warn().
				Str("session_id", string(info.ID)).
				Str("session_name", info.Name).
				Msg("skipping snapshot capture for session with unsupported name")

			continue
		}

		resolved = append(resolved, info.ID)
	}

	return resolved, true
}

func closure(
	snapshot gotmux.Snapshot,
	selected []gotmux.SessionID,
	skipUnsupported bool,
) (map[gotmux.SessionID]bool, error) {
	if len(selected) == 0 {
		return nil, ErrSelection
	}

	wanted := make(map[gotmux.SessionID]bool)

	for _, id := range selected {
		if _, found := snapshot.Session(id); !found {
			return nil, &SessionNotFoundError{ID: id}
		}

		wanted[id] = true
	}

	links := snapshot.Links()

	for {
		if !expandLinkedSessions(snapshot, wanted, links, skipUnsupported) {
			return wanted, nil
		}
	}
}

func expandLinkedSessions(
	snapshot gotmux.Snapshot,
	wanted map[gotmux.SessionID]bool,
	links []gotmux.WindowLinkInfo,
	skipUnsupported bool,
) bool {
	before := len(wanted)
	windows := make(map[gotmux.WindowID]bool)

	for _, link := range links {
		if wanted[link.SessionID] {
			windows[link.WindowID] = true
		}
	}

	for _, link := range links {
		if !windows[link.WindowID] {
			continue
		}

		if skipUnsupported {
			info, found := snapshot.Session(link.SessionID)
			if !found || tmuxserver.IsInternalSession(info.Name) ||
				!model.ValidSessionName(model.Bytes(info.Name)) {
				continue
			}
		}

		wanted[link.SessionID] = true
	}

	return len(wanted) > before
}
