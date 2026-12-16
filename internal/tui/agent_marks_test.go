package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/session"
)

func agentMarksTestModel(t *testing.T) *Model {
	t.Helper()

	model := newTestModel()

	t.Cleanup(func() { model.Close(t.Context()) })

	model.mode = modePopup
	model.displayMode = displayModeAgents
	model.width = 90
	model.height = 24
	model.sessions = []session.Session{
		{
			ID:     "$1",
			Name:   "local-dev",
			Kind:   session.KindLive,
			Origin: session.OriginLocal,
			Agents: []session.AgentSession{
				{
					RegistryID: "a1",
					Harness:    "claude",
					PaneID:     "%1",
					Status:     session.AgentStatusIdle,
				},
				{
					RegistryID: "a2",
					Harness:    "codex",
					PaneID:     "%2",
					Status:     session.AgentStatusRunning,
				},
			},
		},
		{
			ID:     "$9",
			Name:   "remote-box",
			Kind:   session.KindLive,
			Origin: session.OriginSSH,
			RuntimeIdentity: session.RuntimeIdentity{
				ConnectionID:    "vps1",
				ConnectionLabel: "vps1",
			},
			Agents: []session.AgentSession{
				{RegistryID: "r1", Harness: "omp", PaneID: "%10", Status: session.AgentStatusIdle},
			},
		},
	}
	model.refreshDisplaySessions()
	model.filterSessions()
	model.cursor = 0
	model.agentCursor = 0

	return model
}

func TestShiftTabMarksAdvancesAndEscClearsBeforeQuit(t *testing.T) {
	model := agentMarksTestModel(t)

	updateTestModel(t, model, keyShiftTab())

	if got := model.liveMarkedAgentCount(); got != 1 {
		t.Fatalf("marked count after first shift+tab = %d, want 1", got)
	}

	if model.cursor != 0 || model.agentCursor != 1 {
		t.Fatalf("cursor = (%d,%d), want (0,1) after auto-advance", model.cursor, model.agentCursor)
	}

	badge, ok := model.markedAgentsFooterBadge()
	if !ok || stripANSI(badge.text) != "1 marked" {
		t.Fatalf("marked badge = (%q, %v), want (1 marked, true)", stripANSI(badge.text), ok)
	}

	rendered := stripANSI(model.renderList(80, 10))
	if !strings.Contains(rendered, "✓ ") {
		t.Fatalf("rendered list missing mark glyph:\n%s", rendered)
	}

	// First Esc clears marks without closing popup.
	_, cmd := model.Update(keyCode(tea.KeyEsc))
	if cmd != nil {
		t.Fatal("first Esc with active marks returned quit command")
	}

	if got := model.liveMarkedAgentCount(); got != 0 {
		t.Fatalf("marked count after Esc = %d, want 0", got)
	}

	// Second Esc closes popup normally.
	_, cmd = model.Update(keyCode(tea.KeyEsc))
	if cmd == nil {
		t.Fatal("second Esc with no marks did not return quit command")
	}
}

func TestBatchAgentCloseConfirmsDispatchesLocalAndRemoteAndClearsMarks(t *testing.T) {
	model := agentMarksTestModel(t)

	// Mark first local agent (%1), advances to %2, move to remote agent (%10) and mark it.
	updateTestModel(t, model, keyShiftTab())
	model.moveSelectionByStep(1)
	updateTestModel(t, model, keyShiftTab())

	if got := model.liveMarkedAgentCount(); got != 2 {
		t.Fatalf("marked count = %d, want 2", got)
	}

	var dispatched []action.Invocation

	dependenciesForTest(model).RunAction = func(_ context.Context, inv action.Invocation) (any, error) {
		dispatched = append(dispatched, inv)

		input, _ := inv.Input.(action.CloseAgent)

		return action.ClosedAgent{Pane: input.Pane}, nil
	}

	handler := model.handleActionKeys(keyAlt("w"))
	if handler == nil {
		t.Fatal("handleActionKeys(alt+w) returned nil")
	}

	_, _ = handler()

	if model.dialog != dialogConfirm {
		t.Fatalf("dialog = %v, want dialogConfirm", model.dialog)
	}

	dialogText := stripANSI(model.View().Content)
	if !strings.Contains(dialogText, "Close pane (2 marked)?") {
		t.Fatalf("confirm dialog = %q, want batch count", dialogText)
	}

	model.confirmYes = true

	_, cmd := model.Update(keyCode(tea.KeyEnter))
	if cmd == nil {
		t.Fatal("confirming batch close returned nil cmd")
	}

	model.Update(cmd())

	if len(dispatched) != 2 {
		t.Fatalf("dispatched count = %d, want 2", len(dispatched))
	}

	firstInput, ok := dispatched[0].Input.(action.CloseAgent)
	if !ok || dispatched[0].At.Kind != action.LocationLocal || firstInput.Pane != "%1" {
		t.Fatalf(
			"first dispatch = (%+v, %+v), want local %%1",
			dispatched[0].At,
			dispatched[0].Input,
		)
	}

	secondInput, ok := dispatched[1].Input.(action.CloseAgent)
	if !ok || dispatched[1].At.Kind != action.LocationPeer ||
		dispatched[1].At.Connection != "vps1" || secondInput.Pane != "%10" {
		t.Fatalf(
			"second dispatch = (%+v, %+v), want peer vps1 %%10",
			dispatched[1].At,
			dispatched[1].Input,
		)
	}

	if got := model.liveMarkedAgentCount(); got != 0 {
		t.Fatalf("marked count after batch = %d, want 0", got)
	}
}

func TestAgentRowMenuIncludesLifecycleActionsAndBatchLabels(t *testing.T) {
	model := agentMarksTestModel(t)

	handler := model.openRowMenu()
	if handler == nil {
		t.Fatal("openRowMenu() returned nil")
	}

	_, _ = handler()

	labels := make([]string, 0, len(model.menu.entries))
	for _, entry := range model.menu.entries {
		labels = append(labels, entry.label)
	}

	joined := strings.Join(labels, " | ")
	for _, want := range []string{"rename window", "stop agent", "close pane"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("agent menu items = %q, missing %q", joined, want)
		}
	}

	model.closeMenu()
	updateTestModel(t, model, keyShiftTab())
	updateTestModel(t, model, keyShiftTab())

	handler = model.openRowMenu()
	if handler == nil {
		t.Fatal("openRowMenu() with marks returned nil")
	}

	_, _ = handler()

	batchLabels := make([]string, 0, len(model.menu.entries))
	for _, entry := range model.menu.entries {
		batchLabels = append(batchLabels, entry.label)
	}

	batchJoined := strings.Join(batchLabels, " | ")
	for _, want := range []string{"stop 2 agents", "close 2 panes"} {
		if !strings.Contains(batchJoined, want) {
			t.Fatalf("batch agent menu items = %q, missing %q", batchJoined, want)
		}
	}
}
