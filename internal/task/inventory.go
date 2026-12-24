package task

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/integration/tmuxserver"
)

// Live is not Present without a tagged window; its record is never matched to a window by
// guessing.
type Live struct {
	Record      Record
	Present     bool
	SessionID   gotmux.SessionID
	SessionName string
	WindowID    gotmux.WindowID
	WindowIndex int
	WindowName  string
	AgentPane   gotmux.PaneID
	AgentPID    int
	Stalled     bool
}

type PaneTasks struct {
	Socket     string
	TaskByPane map[string]string
}

func PaneTaskFields() []string {
	return []string{
		"pane_id",
		"window_id",
		"session_id",
		"session_name",
		"window_index",
		"window_name",
		"pane_pid",
		OptionTask,
		OptionRole,
	}
}

func Inventory(ctx context.Context, server *gotmux.Server, store Store) ([]Live, error) {
	ledger, err := store.Load(ctx)
	if err != nil {
		return nil, err
	}

	located, err := locateTasks(ctx, server)
	if err != nil {
		return nil, taskError("list_tasks", err)
	}

	return buildInventory(ctx, ledger, located), nil
}

func InventoryFromLedgerAndRecords(
	ctx context.Context,
	ledger Ledger,
	records gotmux.RecordSet,
) []Live {
	return buildInventory(ctx, ledger, locateTasksFromRecords(records))
}

func ReadPaneTasks(ctx context.Context, server *gotmux.Server) (PaneTasks, error) {
	found := PaneTasks{Socket: "", TaskByPane: map[string]string{}}

	records, err := server.QueryRecords(
		ctx,
		gotmux.RecordQuery{
			Kind:   gotmux.ObjectKindPane,
			Fields: []string{"pane_id", OptionTask},
			Filter: "",
		},
	)
	if errors.Is(err, gotmux.ErrNoServer) {
		return found, nil
	}

	if err != nil {
		return found, fmt.Errorf("list task panes: %w", err)
	}

	found.Socket = records.Identity.ReportedSocket

	for _, row := range records.Rows {
		if taskID := row[OptionTask]; taskID != "" {
			found.TaskByPane[row["pane_id"]] = taskID
		}
	}

	return found, nil
}

func buildInventory(ctx context.Context, ledger Ledger, located map[string]Live) []Live {
	live := make([]Live, 0, len(ledger.Tasks))

	for _, record := range ledger.Tasks {
		entry, found := located[record.ID]
		if !found {
			entry = absent()
		}

		entry.Record = record
		entry.Stalled = Stalled(ctx, record)
		live = append(live, entry)
	}

	return live
}

func locateTasks(ctx context.Context, server *gotmux.Server) (map[string]Live, error) {
	records, err := server.QueryRecords(
		ctx,
		gotmux.RecordQuery{
			Kind:   gotmux.ObjectKindPane,
			Fields: PaneTaskFields(),
			Filter: "",
		},
	)
	if errors.Is(err, gotmux.ErrNoServer) {
		return map[string]Live{}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("list task panes: %w", err)
	}

	return locateTasksFromRecords(records), nil
}

func locateTasksFromRecords(records gotmux.RecordSet) map[string]Live {
	located := make(map[string]Live)

	for _, row := range records.Rows {
		if tmuxserver.IsInternalSession(row["session_name"]) {
			continue
		}

		taskID := row[OptionTask]
		if taskID == "" {
			continue
		}

		entry, seen := located[taskID]
		if !seen {
			entry = absent()
			entry.Present = true
			entry.WindowID = gotmux.WindowID(row["window_id"])
			entry.SessionID = gotmux.SessionID(row["session_id"])
			entry.SessionName = row["session_name"]
			entry.WindowIndex, _ = strconv.Atoi(row["window_index"])
			entry.WindowName = row["window_name"]
		}

		if row[OptionRole] == RoleAgent {
			entry.AgentPane = gotmux.PaneID(row["pane_id"])
			entry.AgentPID, _ = strconv.Atoi(row["pane_pid"])
		}

		located[taskID] = entry
	}

	return located
}

func absent() Live {
	return Live{
		Record:      EmptyRecord(),
		Present:     false,
		SessionID:   "",
		SessionName: "",
		WindowID:    "",
		WindowIndex: 0,
		WindowName:  "",
		AgentPane:   "",
		AgentPID:    0,
		Stalled:     false,
	}
}
