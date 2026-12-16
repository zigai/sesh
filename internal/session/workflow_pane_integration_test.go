//go:build (linux || darwin) && integration

package session_test

import (
	"testing"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/session"
)

func TestClosePaneClosesSplitWithoutKillingSibling(t *testing.T) {
	fixture := newWorkflowFixture(t)
	ctx := t.Context()
	live := fixture.newLiveSession(t, "splits")

	windows, err := live.Handle().Windows(ctx)
	if err != nil || len(windows) != 1 {
		t.Fatalf("windows = %v, %v", windows, err)
	}

	panes, err := windows[0].Window().Panes(ctx)
	if err != nil || len(panes) != 1 {
		t.Fatalf("panes = %v, %v", panes, err)
	}

	created, err := panes[0].Handle().Split(ctx, gotmux.SplitOptions{
		Direction: gotmux.DirectionVertical,
		Program:   gotmux.Exec("/bin/sh"),
		Select:    false,
	})
	if err != nil {
		t.Fatal(err)
	}

	row := moveSessionRow(t, fixture.server, live.ID)
	workflow := fixture.workflow(nil, config.HookConfig{})

	outcome, err := workflow.ClosePane(ctx, row, string(created.ID()), false)
	if err != nil {
		t.Fatal(err)
	}

	if !outcome.Closed || outcome.PaneID != string(created.ID()) {
		t.Fatalf("outcome = %+v", outcome)
	}

	remaining, err := windows[0].Window().Panes(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(remaining) != 1 || remaining[0].ID != panes[0].ID {
		t.Fatalf("remaining panes = %+v, want only %s", remaining, panes[0].ID)
	}
}

func TestRenameWindowRenamesWindowAndRejectsMismatchedSession(t *testing.T) {
	fixture := newWorkflowFixture(t)
	ctx := t.Context()
	live := fixture.newLiveSession(t, "alpha")
	other := fixture.newLiveSession(t, "beta")

	windows, err := live.Handle().Windows(ctx)
	if err != nil || len(windows) != 1 {
		t.Fatalf("windows = %v, %v", windows, err)
	}

	panes, err := windows[0].Window().Panes(ctx)
	if err != nil || len(panes) != 1 {
		t.Fatalf("panes = %v, %v", panes, err)
	}

	row := moveSessionRow(t, fixture.server, live.ID)
	otherRow := moveSessionRow(t, fixture.server, other.ID)
	workflow := fixture.workflow(nil, config.HookConfig{})

	if _, err := workflow.RenameWindow(
		ctx,
		session.RenameWindowRequest{Session: otherRow, PaneID: string(panes[0].ID), Name: "wrong"},
	); err == nil {
		t.Fatal("accepted pane belonging to a different session")
	}

	outcome, err := workflow.RenameWindow(
		ctx,
		session.RenameWindowRequest{Session: row, PaneID: string(panes[0].ID), Name: "review"},
	)
	if err != nil {
		t.Fatal(err)
	}

	if outcome.Name != "review" || outcome.WindowID != string(windows[0].Window().ID()) {
		t.Fatalf("outcome = %+v", outcome)
	}

	info, err := windows[0].Window().Info(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if info.Name != "review" {
		t.Fatalf("window name = %q, want review", info.Name)
	}
}
