//go:build linux || darwin

package agents

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/integration/tmuxserver"
)

var emptyPaneLocation PaneLocation

type PaneLocation struct {
	ServerSocket string
	SessionID    string
	SessionName  string
	WindowID     string
	WindowIndex  string
	PaneID       string
	PaneIndex    string
	PanePID      int
	Left         int
	Top          int
	PaneActive   bool
	WindowActive bool
}

func PaneLocationFields() []string {
	return []string{
		"session_id",
		"session_name",
		"window_id",
		"window_index",
		"pane_id",
		"pane_index",
		"pane_pid",
		"pane_left",
		"pane_top",
		"pane_active",
		"window_active",
	}
}

func NormalizeServerSocket(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}

	return filepath.Clean(value)
}

func SameServerSocket(left string, right string) bool {
	left = NormalizeServerSocket(left)
	right = NormalizeServerSocket(right)

	if left == "" || right == "" {
		return true
	}

	if filepath.Base(left) != left && filepath.Base(right) != right {
		return left == right
	}

	return filepath.Base(left) == filepath.Base(right)
}

func ObservePanes(ctx context.Context, server *gotmux.Server) ([]PaneLocation, error) {
	if server == nil {
		return nil, oops.In("agents").
			Code("endpoint_required").
			With("operation", "list_panes").
			Wrap(ErrServerRequired)
	}

	if err := ctx.Err(); err != nil {
		return nil, oops.In("agents").
			Code("operation_canceled").
			With("operation", "list_panes").
			Wrap(err)
	}

	records, err := server.QueryRecords(
		ctx,
		gotmux.RecordQuery{
			Kind:   gotmux.ObjectKindPane,
			Fields: PaneLocationFields(),
			Filter: "",
		},
	)
	if err != nil {
		return nil, oops.In("agents").Code("tmux_failed").With("operation", "list_panes").Wrap(err)
	}

	return PaneLocationsFromRecords(records), nil
}

func PaneLocationsFromRecords(records gotmux.RecordSet) []PaneLocation {
	serverSocket := NormalizeServerSocket(records.Identity.ReportedSocket)
	locations := make([]PaneLocation, 0, len(records.Rows))
	seen := make(map[string]bool, len(records.Rows))

	for _, row := range records.Rows {
		if tmuxserver.IsInternalSession(row["session_name"]) {
			continue
		}

		paneID := row["pane_id"]
		if paneID == "" || seen[paneID] {
			continue
		}

		seen[paneID] = true

		socket := serverSocket
		if socket == "" {
			socket = NormalizeServerSocket(row["socket_path"])
		}

		pid, _ := strconv.Atoi(row["pane_pid"])
		left, _ := strconv.Atoi(row["pane_left"])
		top, _ := strconv.Atoi(row["pane_top"])

		locations = append(locations, PaneLocation{
			ServerSocket: socket,
			SessionID:    row["session_id"],
			SessionName:  row["session_name"],
			WindowID:     row["window_id"],
			WindowIndex:  row["window_index"],
			PaneID:       paneID,
			PaneIndex:    row["pane_index"],
			PanePID:      pid,
			Left:         left,
			Top:          top,
			PaneActive:   strings.TrimSpace(row["pane_active"]) == "1",
			WindowActive: strings.TrimSpace(row["window_active"]) == "1",
		})
	}

	slices.SortFunc(locations, func(left PaneLocation, right PaneLocation) int {
		return cmp.Compare(numericPaneID(left.PaneID), numericPaneID(right.PaneID))
	})

	return locations
}

func PaneLocationFromInfo(pane gotmux.PaneInfo) PaneLocation {
	location := PaneLocation{
		ServerSocket: socketPathOf(pane),
		SessionID:    "",
		SessionName:  "",
		WindowID:     string(pane.WindowID),
		WindowIndex:  "",
		PaneID:       string(pane.ID),
		PaneIndex:    strconv.Itoa(pane.Index),
		PanePID:      pane.PID,
		Left:         pane.Left,
		Top:          pane.Top,
		PaneActive:   pane.Active,
		WindowActive: rawFlag(pane, "window_active"),
	}

	if sessionID, ok := pane.SessionID.Get(); ok {
		location.SessionID = string(sessionID)
	}

	if sessionName, ok := pane.SessionName.Get(); ok {
		location.SessionName = sessionName
	}

	if windowIndex, ok := pane.WindowIndex.Get(); ok {
		location.WindowIndex = strconv.Itoa(windowIndex)
	}

	return location
}

func ActivePanesFromSnapshot(
	panes []gotmux.PaneInfo,
	clients []gotmux.ClientInfo,
) map[string]ActivePane {
	viewedWindows := make(map[string]bool, len(clients))
	attachedSessions := make(map[string]bool, len(clients))

	for _, client := range clients {
		if client.Control {
			continue
		}

		if raw, ok := client.Raw("window_id"); ok {
			if windowID := strings.TrimSpace(string(raw)); windowID != "" {
				viewedWindows[windowID] = true
			}
		}

		if sessionID, ok := client.SessionID.Get(); ok && sessionID != "" {
			attachedSessions[string(sessionID)] = true
		}
	}

	active := make(map[string]ActivePane, len(panes))

	for _, info := range panes {
		loc := PaneLocationFromInfo(info)
		if tmuxserver.IsInternalSession(loc.SessionName) {
			continue
		}

		viewed := viewedWindows[loc.WindowID] ||
			(loc.WindowActive && attachedSessions[loc.SessionID])

		if existing, ok := active[loc.PaneID]; ok {
			existing.PaneActive = existing.PaneActive || loc.PaneActive
			existing.WindowActive = existing.WindowActive || viewed
			active[loc.PaneID] = existing

			continue
		}

		active[loc.PaneID] = ActivePane{
			PaneID:       loc.PaneID,
			WindowID:     loc.WindowID,
			PaneActive:   loc.PaneActive,
			WindowActive: viewed,
		}
	}

	return active
}

func ReadActivePanes(ctx context.Context, server *gotmux.Server) (map[string]ActivePane, error) {
	if server == nil {
		return nil, oops.In("agents").
			Code("endpoint_required").
			With("operation", "list_panes").
			Wrap(ErrServerRequired)
	}

	if err := ctx.Err(); err != nil {
		return nil, oops.In("agents").
			Code("operation_canceled").
			With("operation", "list_panes").
			Wrap(err)
	}

	result, err := server.Read(
		ctx,
		gotmux.ReadRequest{
			Panes: gotmux.PresentValue(gotmux.QueryOptions{
				Filter:      "",
				ExtraFields: []string{"window_active"},
			}),
			Clients: gotmux.PresentValue(gotmux.QueryOptions{
				Filter:      "",
				ExtraFields: []string{"window_id"},
			}),
		},
	)
	if err != nil {
		return nil, oops.In("agents").Code("tmux_failed").With("operation", "list_panes").Wrap(err)
	}

	return ActivePanesFromSnapshot(result.Panes, result.Clients), nil
}

func FindPane(panes []PaneLocation, paneID string, serverSocket string) (PaneLocation, bool) {
	links := FindPanes(panes, paneID, serverSocket)
	if len(links) == 0 {
		return emptyPaneLocation, false
	}

	return links[0], true
}

func FindPanes(panes []PaneLocation, paneID string, serverSocket string) []PaneLocation {
	links := make([]PaneLocation, 0, 1)

	for _, pane := range panes {
		if pane.PaneID == paneID && SameServerSocket(pane.ServerSocket, serverSocket) {
			links = append(links, pane)
		}
	}

	return links
}

func FindPaneForSession(
	panes []PaneLocation,
	paneID string,
	serverSocket string,
	sessionID string,
) (PaneLocation, bool) {
	links := FindPanes(panes, paneID, serverSocket)
	if len(links) == 0 {
		return emptyPaneLocation, false
	}

	if sessionID != "" {
		for _, link := range links {
			if link.SessionID == sessionID {
				return link, true
			}
		}
	}

	return links[0], true
}

func socketPathOf(pane gotmux.PaneInfo) string {
	raw, ok := pane.Raw("socket_path")
	if !ok {
		return ""
	}

	return NormalizeServerSocket(string(raw))
}

func rawFlag(pane gotmux.PaneInfo, name string) bool {
	raw, ok := pane.Raw(name)
	if !ok {
		return false
	}

	return strings.TrimSpace(string(raw)) == "1"
}

func numericPaneID(id string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "%"))
	if err != nil {
		return 0
	}

	return n
}
