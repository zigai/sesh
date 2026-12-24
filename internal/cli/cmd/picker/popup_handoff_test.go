//go:build linux || darwin

package picker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/tui"
)

func TestBuildPickerModelUnknownPresentation(t *testing.T) {
	t.Parallel()

	_, err := buildPickerModel(t.Context(), presentation(255), nil, nil, tui.Services{})
	if !errors.Is(err, errUnknownPickerPresentation) {
		t.Fatalf("expected errUnknownPickerPresentation, got %v", err)
	}

	oopsErr, ok := oops.AsOops(err)
	if !ok {
		t.Fatalf("expected oops error, got %T", err)
	}

	if oopsErr.Domain() != "cli" || oopsErr.Context()["operation"] != "initialize_picker_model" {
		t.Fatalf(
			"unexpected oops metadata: domain=%q context=%v",
			oopsErr.Domain(),
			oopsErr.Context(),
		)
	}
}

func TestPopupPickerDefersAgentViewsInMemory(t *testing.T) {
	t.Parallel()

	alpha := session.HistoryIdentity{Origin: "local", Socket: "/tmp/tmux.sock", Name: "alpha"}
	beta := session.HistoryIdentity{Origin: "local", Socket: "/tmp/tmux.sock", Name: "beta"}

	dir := filepath.Join(t.TempDir(), "history")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	history := filepath.Join(dir, "history.json")
	inline := &services{popupChild: false, workspace: app.Workspace{History: history}}

	write := inline.RecordAgentViews([]tui.AgentView{{Session: alpha, PaneID: "%1"}})
	if write == nil {
		t.Fatal("an inline picker deferred agent views; it must hand back their write")
	}

	if err := write(t.Context()); err != nil {
		t.Fatalf("inline agent view write error = %v", err)
	}

	saved, err := session.NewHistoryStore(history).Load()
	if err != nil || saved.LastAgentViewUnixNano(alpha, "%1") == 0 {
		t.Fatalf("inline agent view write saved %+v, %v; want the alpha view", saved, err)
	}

	popup := &services{popupChild: true}
	if popup.RecordAgentViews(
		[]tui.AgentView{{Session: alpha, PaneID: "%1"}, {Session: beta, PaneID: "%2"}},
	) != nil {
		t.Fatal("a popup picker handed back a history write; it must keep the views")
	}

	popup.RecordAgentViews([]tui.AgentView{{Session: alpha, PaneID: "%1"}})

	got := popup.takeDeferredAgentViews()
	want := []tui.AgentView{{Session: beta, PaneID: "%2"}, {Session: alpha, PaneID: "%1"}}

	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("deferred views = %+v, want each view once, latest last: %+v", got, want)
	}

	if rest := popup.takeDeferredAgentViews(); len(rest) != 0 {
		t.Fatalf("deferred views after take = %+v, want none", rest)
	}
}
