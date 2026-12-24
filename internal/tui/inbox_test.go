package tui

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/inbox"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/work"
)

const (
	inboxTestHost    = "devbox"
	inboxTestHarness = "claude"
)

var (
	errTranscriptUnreadable = errors.New("transcript unreadable")
	errLedgerBroken         = errors.New("ledger is broken\nbad record")
)

type memoryInbox struct {
	state inbox.State
}

func (store *memoryInbox) LoadInbox(context.Context) (inbox.State, error) {
	return store.state, nil
}

func (store *memoryInbox) UpdateInbox(
	_ context.Context,
	change func(*inbox.State) error,
) (inbox.State, error) {
	err := change(&store.state)

	return store.state, err
}

func inboxTestRecord(id string, state task.State) task.Record {
	record := task.EmptyRecord()
	record.ID = id
	record.Kind = task.KindProject
	record.State = state
	record.Project = "/work/api"
	record.Harness = inboxTestHarness
	record.Directory = "/work/trees/api-" + id
	record.Branch = "wt/main/" + id
	record.Base = "main"
	record.Title = id

	return record
}

func inboxTestLive(record task.Record, pane string) task.Live {
	return task.Live{
		Record:      record,
		Present:     pane != "",
		SessionID:   "$1",
		SessionName: testSupportSessionAlphaName,
		WindowID:    "@1",
		WindowIndex: 2,
		WindowName:  record.Title,
		AgentPane:   gotmux.PaneID(pane),
	}
}

func inboxTestAgent(
	name string, pane string,
	status session.AgentStatus,
	since time.Time,
) session.AgentSession {
	agent := emptyAgentSession()
	agent.PaneID = pane
	agent.Harness = inboxTestHarness
	agent.HarnessSession = name
	agent.SessionID = "conversation-" + name
	agent.ProjectRoot = "/work/api"
	agent.CWD = "/work/api"
	agent.Status = status
	agent.StatusSince = since

	return agent
}

func newInboxTestModel(t *testing.T, tasks []task.Live, agents []session.AgentSession) *Model {
	t.Helper()

	model := newTestModel()
	model.sessions = []session.Session{
		{
			ID:         "$1",
			Name:       testSupportSessionAlphaName,
			Kind:       session.KindLive,
			Origin:     session.OriginLocal,
			Agents:     agents,
			AgentTotal: len(agents),
		},
	}
	model.tasks = tasks
	model.deps.Inbox = &memoryInbox{
		state: inbox.State{Version: inbox.Version, Snoozes: nil, Unseen: nil},
	}
	model.displayMode = displayModeInbox
	model.config.Inbox.Collapsed = nil
	refreshInbox(model)

	return model
}

func refreshInbox(model *Model) {
	model.refreshDisplaySessions()
	model.filterSessions()
}

func markViewed(model *Model, pane string, at time.Time) {
	model.state.RecordAgentViewAt(model.sessions[0].HistoryIdentity(), pane, at)
}

func inboxRowsForTest(model *Model) map[string][]string {
	rows := make(map[string][]string)

	for _, group := range model.filtered {
		key := group.Name
		if section, ok := strings.CutPrefix(
			group.ID,
			inboxGroupIDPrefix,
		); ok &&
			model.inboxGroup == config.InboxGroupState {
			key = section
		}

		for _, agent := range group.Agents {
			rows[key] = append(rows[key], agent.HarnessSession)
		}
	}

	return rows
}

func selectInboxRow(t *testing.T, model *Model, name string) {
	t.Helper()

	for groupIndex, group := range model.filtered {
		for agentIndex, agent := range group.Agents {
			if agent.HarnessSession == name {
				model.selectListRow(popupListRow{sessionIndex: groupIndex, agentIndex: agentIndex})

				return
			}
		}
	}

	t.Fatalf("no inbox row %q in %v", name, inboxRowsForTest(model))
}

func runHandler(t *testing.T, model *Model, handler func() (tea.Model, tea.Cmd)) {
	t.Helper()

	if handler == nil {
		t.Fatal("handler is nil")
	}

	_, cmd := handler()
	if cmd != nil {
		updateTestModel(t, model, cmd())
	}
}

func assertInboxRows(t *testing.T, model *Model, want map[string][]string) {
	t.Helper()

	got := inboxRowsForTest(model)
	for section, names := range want {
		if strings.Join(got[section], ",") != strings.Join(names, ",") {
			t.Errorf("section %q = %v, want %v", section, got[section], names)
		}
	}

	if len(got) != len(want) {
		t.Fatalf("sections = %v, want only %v", got, want)
	}
}

func TestInboxSectionsFollowAgentStateSeenMarksAndTasks(t *testing.T) {
	now := time.Now()
	older, newer := now.Add(-2*time.Hour), now.Add(-time.Hour)

	commits := inboxTestAgent("commits", "%5", session.AgentStatusIdle, older)
	commits.GitUnmerged = 2

	merged := inboxTestRecord("merged", task.StateActive)
	merged.PR = task.PullRequest{Number: 4, State: task.PRMerged, URL: ""}

	approval := inboxTestAgent("approval", "%8", session.AgentStatusWaiting, older)
	approval.WaitingReason = "permission"
	question := inboxTestAgent("question", "%9", session.AgentStatusWaiting, older)
	question.WaitingReason = "question"
	limited := inboxTestAgent("limited", "%10", session.AgentStatusFailed, older)
	limited.FailureReason = "usage_limit"

	stalled := inboxTestLive(inboxTestRecord("stalled", task.StateCreating), "")
	stalled.Stalled = true

	model := newInboxTestModel(t, []task.Live{
		inboxTestLive(inboxTestRecord("asleep", task.StateSleeping), ""),
		inboxTestLive(merged, ""),
		stalled,
		inboxTestLive(inboxTestRecord("starting", task.StateCreating), ""),
	}, []session.AgentSession{
		inboxTestAgent("busy", "%1", session.AgentStatusRunning, older),
		inboxTestAgent("asking", "%2", session.AgentStatusWaiting, older),
		inboxTestAgent("fresh-old", "%3", session.AgentStatusIdle, older),
		inboxTestAgent("fresh-new", "%4", session.AgentStatusIdle, newer),
		commits,
		inboxTestAgent("seen", "%6", session.AgentStatusIdle, older),
		inboxTestAgent("broke", "%7", session.AgentStatusFailed, older),
		approval, question, limited,
	})
	markViewed(model, "%5", now)
	markViewed(model, "%6", now)
	refreshInbox(model)

	assertInboxRows(t, model, map[string][]string{
		config.InboxReady:    {"fresh-new", "fresh-old"},
		config.InboxFailed:   {"broke", "stalled"},
		config.InboxApproval: {"approval"},
		config.InboxQuestion: {"question"},
		config.InboxNeedsYou: {"asking"},
		config.InboxLimited:  {"limited"},
		config.InboxToMerge:  {"commits"},
		config.InboxWorking:  {"busy"},
		config.InboxPaused:   {"asleep"},
		config.InboxSeen:     {"seen", "merged"},
	})
}

func TestInboxSectionsFollowTheConfiguredOrderLabelsAndHiddenSections(t *testing.T) {
	model := newInboxTestModel(t, nil, []session.AgentSession{
		inboxTestAgent("busy", "%1", session.AgentStatusRunning, time.Now()),
		inboxTestAgent("asking", "%2", session.AgentStatusWaiting, time.Now()),
		inboxTestAgent("fresh", "%3", session.AgentStatusIdle, time.Now()),
	})
	model.config.Inbox.Sections = []string{config.InboxNeedsYou, config.InboxReady}
	model.config.Inbox.Labels = map[string]string{config.InboxReady: "new"}
	refreshInbox(model)

	if names := sessionNamesForTest(
		model.filtered,
	); !slices.Equal(
		names,
		[]string{"Needs you", "new"},
	) {
		t.Fatalf("sections = %v, want Needs you then new", names)
	}
}

func TestSnoozeUntilNextMessageEndsWhenTheAgentFinishesAnotherTurn(t *testing.T) {
	model := newInboxTestModel(t, nil, []session.AgentSession{
		inboxTestAgent("fresh", "%1", session.AgentStatusIdle, time.Now().Add(-time.Minute)),
	})

	runHandler(
		t,
		model,
		model.invokeAction(
			action.InboxSnooze.ID,
			action.Values{"until": {config.SnoozeNextMessage}},
		),
	)
	assertInboxRows(t, model, map[string][]string{config.InboxSnoozed: {"fresh"}})

	model.sessions[0].Agents[0].Status = session.AgentStatusRunning
	model.sessions[0].Agents[0].StatusSince = time.Now().Add(time.Second)
	refreshInbox(model)
	assertInboxRows(t, model, map[string][]string{config.InboxSnoozed: {"fresh"}})

	model.sessions[0].Agents[0].Status = session.AgentStatusIdle
	model.sessions[0].Agents[0].StatusSince = time.Now().Add(2 * time.Second)
	refreshInbox(model)
	assertInboxRows(t, model, map[string][]string{config.InboxReady: {"fresh"}})
}

func TestTimedSnoozeEndsAtItsTime(t *testing.T) {
	agent := inboxTestAgent("fresh", "%1", session.AgentStatusIdle, time.Now().Add(-time.Hour))
	model := newInboxTestModel(t, nil, []session.AgentSession{agent})
	snooze := inbox.Snooze{
		Key:           conversationKey(agent),
		UntilUnix:     time.Now().Add(time.Hour).Unix(),
		SnoozedAtUnix: time.Now().UnixNano(),
	}

	model.inbox.PutSnooze(snooze)
	refreshInbox(model)
	assertInboxRows(t, model, map[string][]string{config.InboxSnoozed: {"fresh"}})

	snooze.UntilUnix = time.Now().Add(-time.Minute).Unix()
	model.inbox.PutSnooze(snooze)
	refreshInbox(model)
	assertInboxRows(t, model, map[string][]string{config.InboxReady: {"fresh"}})
}

func TestSnoozeWithoutATimeOffersTheConfiguredChoices(t *testing.T) {
	model := newInboxTestModel(t, nil, []session.AgentSession{
		inboxTestAgent("fresh", "%1", session.AgentStatusIdle, time.Now()),
	})
	model.config.Inbox.Snooze = []string{"30m", config.SnoozeNextMessage}

	runHandler(t, model, model.invokeAction(action.InboxSnooze.ID, action.Values{}))

	if model.menu == nil || model.dialog != dialogNone {
		t.Fatalf(
			"snooze without a time opened menu %v and dialog %v, want only the choices",
			model.menu,
			model.dialog,
		)
	}

	labels := make([]string, 0, len(model.menu.entries))
	for _, entry := range model.menu.entries {
		labels = append(labels, entry.label)
	}

	if !slices.Equal(labels, []string{"30m", config.SnoozeNextMessage, snoozeCustomLabel}) {
		t.Fatalf("choices = %v", labels)
	}

	runHandler(t, model, model.runMenuEntry(0))
	assertInboxRows(t, model, map[string][]string{config.InboxSnoozed: {"fresh"}})
}

func TestMarkUnseenReturnsARowToDoneUntilItIsSeenAgain(t *testing.T) {
	model := newInboxTestModel(t, nil, []session.AgentSession{
		inboxTestAgent("seen", "%1", session.AgentStatusIdle, time.Now().Add(-time.Hour)),
	})
	markViewed(model, "%1", time.Now().Add(-time.Minute))
	refreshInbox(model)
	assertInboxRows(t, model, map[string][]string{config.InboxSeen: {"seen"}})

	runHandler(t, model, model.invokeAction(action.InboxUnseen.ID, action.Values{}))
	assertInboxRows(t, model, map[string][]string{config.InboxReady: {"seen"}})

	runHandler(t, model, model.invokeAction(action.InboxSeen.ID, action.Values{}))
	assertInboxRows(t, model, map[string][]string{config.InboxSeen: {"seen"}})
}

func TestInboxGroupsByProjectAndMachineKeepingEqualPaneIDsApart(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Remote.Enabled = true
	cfg.Remote.Connections = []config.RemoteConnectionConfig{
		{ID: inboxTestHost, Host: inboxTestHost},
	}

	web := inboxTestAgent("web-agent", "%2", session.AgentStatusWaiting, time.Now())
	web.ProjectRoot = "/work/web"

	model := loaderTestModel(t, cfg, Dependencies{})
	model.sessions = []session.Session{
		{
			ID:         "$1",
			Name:       testSupportSessionAlphaName,
			Kind:       session.KindLive,
			Origin:     session.OriginLocal,
			AgentTotal: 2,
			Agents: []session.AgentSession{
				inboxTestAgent("here", "%1", session.AgentStatusRunning, time.Now()),
				web,
			},
		},
	}
	model.handleRemoteCatalog(remoteCatalogMsg{catalog: RemoteCatalog{
		GeneratedAt: time.Now(),
		Connections: []RemoteConnection{{
			ID: inboxTestHost, Label: inboxTestHost, Connected: true, LastSeen: time.Now(),
			Sessions: []session.Session{
				{
					ID:         "$1",
					Name:       "shop",
					Kind:       session.KindLive,
					AgentTotal: 1,
					Agents: []session.AgentSession{
						inboxTestAgent("there", "%1", session.AgentStatusRunning, time.Now()),
					},
				},
			},
			Tasks: nil,
		}},
	}})
	model.displayMode = displayModeInbox
	model.inboxGroup = config.InboxGroupProject
	refreshInbox(model)

	assertInboxRows(t, model, map[string][]string{
		"web":        {"web-agent"},
		"api":        {"here"},
		"api@devbox": {"there"},
	})

	selectInboxRow(t, model, "there")

	if item, ok := model.selectedInboxItem(); !ok || item.agent.HarnessSession != "there" ||
		item.host.label != inboxTestHost {
		t.Fatalf(
			"selected = %q on %q, want there on devbox",
			item.agent.HarnessSession,
			item.host.label,
		)
	}
}

func TestInboxFocusedAgentKeysDistinguishHostsWithEqualPaneIDs(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Remote.Enabled = true
	cfg.Remote.Connections = []config.RemoteConnectionConfig{
		{ID: inboxTestHost, Host: inboxTestHost},
	}

	now := time.Now()
	model := loaderTestModel(t, cfg, Dependencies{})
	model.sessions = []session.Session{
		{
			ID:         "$1",
			Name:       testSupportSessionAlphaName,
			Kind:       session.KindLive,
			Origin:     session.OriginLocal,
			AgentTotal: 1,
			Agents: []session.AgentSession{
				inboxTestAgent("here", "%1", session.AgentStatusRunning, now),
			},
		},
	}
	model.handleRemoteCatalog(remoteCatalogMsg{catalog: RemoteCatalog{
		GeneratedAt: now,
		Connections: []RemoteConnection{{
			ID: inboxTestHost, Label: inboxTestHost, Connected: true, LastSeen: now,
			Sessions: []session.Session{
				{
					ID:         "$1",
					Name:       "shop",
					Kind:       session.KindLive,
					AgentTotal: 1,
					Agents: []session.AgentSession{
						inboxTestAgent("there", "%1", session.AgentStatusRunning, now),
					},
				},
			},
		}},
	}})
	model.displayMode = displayModeInbox
	model.inboxGroup = config.InboxGroupState
	refreshInbox(model)

	if len(model.filtered) != 1 || len(model.filtered[0].Agents) != 2 {
		t.Fatalf("inbox rows = %v, want both agents in one state group", inboxRowsForTest(model))
	}

	group := model.filtered[0]
	pressSessionKey(model, model.sessionKey(group))

	for slot, agent := range group.Agents {
		want := model.agentKeys()[slot : slot+1]
		if got := model.focusedAgentKey(group, agent); got != want {
			t.Errorf(
				"agent %q on host %q has key %q, want %q",
				agent.HarnessSession,
				agent.Host,
				got,
				want,
			)
		}
	}
}

func TestInboxGroupKeyOnlyOpensASelectionInItsGroup(t *testing.T) {
	for _, tt := range []struct {
		name       string
		leaveGroup bool
	}{
		{name: "selection in the focused group", leaveGroup: false},
		{name: "selection in another group", leaveGroup: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			model := newInboxTestModel(t, nil, []session.AgentSession{
				inboxTestAgent("first", "%1", session.AgentStatusRunning, now),
				inboxTestAgent("second", "%2", session.AgentStatusRunning, now.Add(-time.Minute)),
				inboxTestAgent("other", "%3", session.AgentStatusWaiting, now),
			})
			model.mode = modePopup
			selectInboxRow(t, model, "first")

			group := model.filtered[model.cursor]
			letter := model.sessionKey(group)
			pressSessionKey(model, letter)

			if model.focusedSession != group.RuntimeKey() {
				t.Fatal("the group key did not focus its group")
			}

			if tt.leaveGroup {
				model.moveAgentGroup(1)
			} else {
				pressKey(model, keyCode(tea.KeyDown))
			}

			runSessionKey(model, letter)

			if tt.leaveGroup {
				if switchedSession(model) != "" {
					t.Fatalf(
						"the group key opened a different group's session %q",
						switchedSession(model),
					)
				}

				if model.focusedSession != group.RuntimeKey() ||
					model.filtered[model.cursor].ID != group.ID ||
					model.agentCursor != 0 {
					t.Fatalf(
						"selection = %d/%d with focus %q, want the original group's first agent",
						model.cursor,
						model.agentCursor,
						model.focusedSession,
					)
				}
			} else if switchedPane(model) != "%2" {
				t.Fatalf(
					"switch pane = %q, want the selected second agent",
					switchedPane(model),
				)
			}
		})
	}
}

func TestInboxActsOnRemoteTasksOnTheirMachine(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Remote.Enabled = true
	cfg.Remote.Connections = []config.RemoteConnectionConfig{
		{ID: inboxTestHost, Host: inboxTestHost},
	}

	model := loaderTestModel(t, cfg, Dependencies{})
	model.handleRemoteCatalog(remoteCatalogMsg{catalog: RemoteCatalog{
		GeneratedAt: time.Now(),
		Connections: []RemoteConnection{{
			ID: inboxTestHost, Label: inboxTestHost, Connected: true, LastSeen: time.Now(),
			Sessions: []session.Session{
				{
					ID:         "$1",
					Name:       "shop",
					Kind:       session.KindLive,
					AgentTotal: 1,
					Agents: []session.AgentSession{
						inboxTestAgent("t7", "%1", session.AgentStatusRunning, time.Now()),
					},
				},
			},
			Tasks: []task.Live{inboxTestLive(inboxTestRecord("t7", task.StateActive), "%1")},
		}},
	}})
	model.displayMode = displayModeInbox
	refreshInbox(model)
	selectInboxRow(t, model, "t7")

	subject, ok := model.actionSubject(action.TaskSleep.Describe())
	if !ok || subject.At != action.Peer(inboxTestHost) || subject.Task != "t7" {
		t.Fatalf("subject = %+v, %v; want t7 on devbox", subject, ok)
	}
}

func TestEnterOnTaskFocusesItsAgentPaneInTheOwningSession(t *testing.T) {
	model := newInboxTestModel(
		t,
		[]task.Live{inboxTestLive(inboxTestRecord("t1", task.StateActive), "%9")},
		nil,
	)

	activated := ""

	deps := dependenciesForTest(model)
	deps.TmuxActivatePane = func(_ context.Context, sessionName string, paneID string) error {
		activated = sessionName + " " + paneID
		return nil
	}

	_, cmd := model.handleInboxEnter(model.selectedListRow())()
	if msg, ok := cmd().(sessionActionResultMsg); !ok || msg.err != nil || activated != "alpha %9" {
		t.Fatalf("enter = %#v, activated %q; want alpha %%9", msg, activated)
	}
}

func TestInboxHeadingsAreNotSelectable(t *testing.T) {
	model := newInboxTestModel(
		t,
		[]task.Live{inboxTestLive(inboxTestRecord("t1", task.StateActive), "%1")},
		nil,
	)

	if model.rowSelectable(popupListRow{sessionIndex: 0, agentIndex: parentAgentIndex}) {
		t.Fatal("section heading is selectable")
	}

	if found, ok := model.selectedInboxItem(); !ok || found.live.Record.ID != "t1" {
		t.Fatalf("selected task = %q/%v, want t1", found.live.Record.ID, ok)
	}
}

func TestRowMenuListsOnlyTheEntriesThatApply(t *testing.T) {
	model := newInboxTestModel(t, nil, []session.AgentSession{
		inboxTestAgent("fresh", "%1", session.AgentStatusIdle, time.Now()),
	})
	model.config.Menu.Agent = []string{
		config.MenuGo,
		config.MenuDivider,
		config.MenuUnsnooze,
		config.MenuSnooze,
		config.MenuSeen,
		config.MenuMerge,
		config.MenuSleep,
	}
	model.config.Menu.Session = nil
	model = updateTestModel(t, model, tea.WindowSizeMsg{Width: 80, Height: 24})

	runHandler(t, model, model.openRowMenu())

	if model.menu == nil {
		t.Fatal("row menu did not open")
	}

	if top := stripANSI(model.menuLines()[0]); strings.Trim(top, "╭─╮") != "" {
		t.Fatalf("context menu has a title in its top border: %q", top)
	}

	labels := make([]string, 0, len(model.menu.entries))
	for _, entry := range model.menu.entries {
		labels = append(labels, entry.label)
	}

	if !slices.Equal(labels, []string{"open", "", config.MenuSnooze, config.MenuSeen}) {
		t.Fatalf("menu = %q, want open, a divider, snooze and seen", labels)
	}

	updateTestModel(t, model, keyCode(tea.KeyEscape))

	if model.menu != nil {
		t.Fatal("escape left the menu open")
	}
}

func TestRowMenuOffersMergeForCommitsNotOnTheBase(t *testing.T) {
	agent := inboxTestAgent("ahead", "%1", session.AgentStatusIdle, time.Now())
	agent.GitUnmerged = 1
	model := newInboxTestModel(t, nil, []session.AgentSession{agent})
	model.config.Menu.Agent = []string{config.MenuMerge}
	model.config.Menu.Session = nil

	runHandler(t, model, model.openRowMenu())

	if model.menu == nil || len(model.menu.entries) != 1 ||
		model.menu.entries[0].label != config.MenuMerge {
		t.Fatalf("menu = %+v, want merge", model.menu)
	}
}

func TestMergedTaskShowsRecordedPullRequestOnceGitHubNoLongerListsIt(t *testing.T) {
	record := inboxTestRecord("t1", task.StateActive)
	record.PR = task.PullRequest{Number: 42, State: task.PRMerged, URL: ""}
	model := newInboxTestModel(t, []task.Live{inboxTestLive(record, "%1")}, nil)
	model.width, model.height = 160, 30

	if frame := stripANSI(model.renderFrame()); !strings.Contains(frame, "#42") {
		t.Fatalf("frame lacks recorded PR:\n%s", frame)
	}
}

func TestTaskWhosePullRequestClosedUnmergedIsNotShownAsMerged(t *testing.T) {
	now := time.Now()

	merged := inboxTestRecord("merged", task.StateActive)
	merged.PR = task.PullRequest{Number: 4, State: task.PRMerged, URL: ""}
	closed := inboxTestRecord("closed", task.StateActive)
	closed.PR = task.PullRequest{Number: 5, State: task.PRClosed, URL: ""}
	windowless := inboxTestRecord("windowless", task.StateActive)
	windowless.PR = task.PullRequest{Number: 6, State: task.PRClosed, URL: ""}

	mergedAgent := inboxTestAgent("merged", "%1", session.AgentStatusIdle, now.Add(-time.Hour))
	mergedAgent.GitUnmerged = 2
	closedAgent := inboxTestAgent("closed", "%2", session.AgentStatusIdle, now.Add(-time.Hour))
	closedAgent.GitUnmerged = 2

	model := newInboxTestModel(t, []task.Live{
		inboxTestLive(merged, "%1"),
		inboxTestLive(closed, "%2"),
		inboxTestLive(windowless, ""),
	}, []session.AgentSession{mergedAgent, closedAgent})
	markViewed(model, "%1", now)
	markViewed(model, "%2", now)
	refreshInbox(model)

	assertInboxRows(t, model, map[string][]string{
		config.InboxToMerge: {"closed", "windowless"},
		config.InboxSeen:    {"merged"},
	})

	statuses := make(map[string]session.AgentStatus)

	for _, group := range model.filtered {
		for _, agent := range group.Agents {
			statuses[agent.HarnessSession] = agent.Status
		}
	}

	want := map[string]session.AgentStatus{
		"merged":     session.AgentStatusMerged,
		"closed":     session.AgentStatusIdle,
		"windowless": session.AgentStatusUnknown,
	}
	for name, status := range want {
		if statuses[name] != status {
			t.Errorf("%s status = %q, want %q", name, statuses[name], status)
		}
	}
}

func TestCyclingThroughEmptyInboxKeepsTheSessionSelection(t *testing.T) {
	model := newTestModel()
	model.sessions = []session.Session{
		{ID: "$1", Name: "first", Kind: session.KindLive},
		{ID: "$2", Name: "second", Kind: session.KindLive},
	}
	model.displayModes = []displayMode{displayModeSesh, displayModeInbox}
	refreshInbox(model)
	model.cursor = 1

	model.cycleDisplayMode()
	model.cycleDisplayMode()

	if got := model.filtered[model.cursor].ID; got != "$2" {
		t.Fatalf("selection after INBOX = %s, want $2", got)
	}
}

func TestUnreachableHostShowsOneDimmedOfflineLine(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Remote.Enabled = true
	cfg.Remote.Connections = []config.RemoteConnectionConfig{
		{ID: inboxTestHost, Host: inboxTestHost},
	}

	model := loaderTestModel(t, cfg, Dependencies{})
	model.sessions = []session.Session{
		{
			ID:         "$1",
			Name:       testSupportSessionAlphaName,
			Kind:       session.KindLive,
			Origin:     session.OriginLocal,
			AgentTotal: 1,
			Agents: []session.AgentSession{
				inboxTestAgent("here", "%1", session.AgentStatusRunning, time.Now()),
			},
		},
	}
	model.handleRemoteCatalog(remoteCatalogMsg{catalog: RemoteCatalog{
		GeneratedAt: time.Now(),
		Connections: []RemoteConnection{
			{
				ID:        inboxTestHost,
				Label:     inboxTestHost,
				Connected: false,
				LastSeen:  time.Now().Add(-time.Hour),
				LastError: "connection_failed",
			},
		},
	}})
	model.displayMode = displayModeInbox
	refreshInbox(model)
	model.width, model.height = 120, 20

	frame := stripANSI(model.renderFrame())
	if strings.Count(frame, "devbox offline") != 1 || strings.Contains(frame, "Sessions") {
		t.Fatalf("frame does not show devbox offline once, without a sessions divider:\n%s", frame)
	}

	last := popupListRow{sessionIndex: len(model.filtered) - 1, agentIndex: parentAgentIndex}
	if !model.inboxDims(last) || model.rowSelectable(last) {
		t.Fatal("offline line is not a dimmed, unselectable heading")
	}
}

func TestAMultilineLoadErrorStaysOnOneLineOfTheEmptyInbox(t *testing.T) {
	model := newInboxTestModel(t, nil, nil)
	model.tasksErr = errLedgerBroken
	model.width, model.height = 80, 12

	frame := stripANSI(model.renderFrame())
	if !strings.Contains(frame, "Unable to load tasks: ledger is broken bad record") {
		t.Fatalf("frame does not show the load error on one line:\n%s", frame)
	}

	for line := range strings.SplitSeq(frame, "\n") {
		if width := lipgloss.Width(line); width != model.width {
			t.Fatalf("frame line is %d cells wide, want %d:\n%s", width, model.width, frame)
		}
	}
}

func TestAHostOnAnotherProtocolAsksForTheSameSeshVersion(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Remote.Enabled = true
	cfg.Remote.Connections = []config.RemoteConnectionConfig{
		{ID: inboxTestHost, Host: inboxTestHost},
	}

	model := loaderTestModel(t, cfg, Dependencies{})
	model.handleRemoteCatalog(remoteCatalogMsg{catalog: RemoteCatalog{
		GeneratedAt: time.Now(),
		Connections: []RemoteConnection{
			{
				ID:        inboxTestHost,
				Label:     inboxTestHost,
				Connected: false,
				LastSeen:  time.Now(),
				LastError: RemoteErrorIncompatibleProtocol,
			},
		},
	}})
	model.displayMode = displayModeInbox
	refreshInbox(model)
	model.width, model.height = 120, 20

	frame := stripANSI(model.renderFrame())
	if !strings.Contains(frame, "devbox needs the same sesh version") ||
		strings.Contains(frame, "devbox offline") {
		t.Fatalf("frame does not ask for the same sesh version on devbox:\n%s", frame)
	}
}

func TestInboxActsOnARemoteTaskWithoutAWindowOnItsMachine(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Remote.Enabled = true
	cfg.Remote.Connections = []config.RemoteConnectionConfig{
		{ID: inboxTestHost, Host: inboxTestHost},
	}

	model := loaderTestModel(t, cfg, Dependencies{})
	model.handleRemoteCatalog(remoteCatalogMsg{catalog: RemoteCatalog{
		GeneratedAt: time.Now(),
		Connections: []RemoteConnection{{
			ID: inboxTestHost, Label: inboxTestHost, Connected: true, LastSeen: time.Now(),
			Tasks: []task.Live{inboxTestLive(inboxTestRecord("t8", task.StateSleeping), "")},
		}},
	}})
	model.displayMode = displayModeInbox
	refreshInbox(model)
	selectInboxRow(t, model, "t8")

	subject, ok := model.actionSubject(action.TaskWake.Describe())
	if !ok || subject.At != action.Peer(inboxTestHost) || subject.Task != "t8" {
		t.Fatalf("subject = %+v, %v; want t8 on devbox", subject, ok)
	}
}

type fakeReports struct {
	reports map[string]string
	reads   []string
	err     error
}

func (source *fakeReports) LastReport(
	_ context.Context,
	agent session.AgentSession,
) (string, error) {
	source.reads = append(source.reads, agent.SessionID)

	return source.reports[agent.SessionID], source.err
}

func loadEvidence(t *testing.T, model *Model) {
	t.Helper()

	if cmd := model.loadEvidenceCommand(); cmd != nil {
		updateTestModel(t, model, cmd())
	}
}

func TestInboxReadsEachFinishedTurnsEvidenceOnceAndShowsIt(t *testing.T) {
	finished := inboxTestAgent("fresh", "%1", session.AgentStatusIdle, time.Now().Add(-time.Minute))
	finished.SessionPath = "/history/fresh.jsonl"
	busy := inboxTestAgent("busy", "%2", session.AgentStatusRunning, time.Now())
	busy.SessionPath = "/history/busy.jsonl"

	model := newInboxTestModel(t, nil, []session.AgentSession{finished, busy})
	model.width, model.height = 160, 30
	reports := &fakeReports{reports: map[string]string{
		finished.SessionID: "Done.\n\n**Evidence**\n- `shots/login.png`\n- https://example.com/pr/4\n",
	}}
	dependenciesForTest(model).LastReport = reports.LastReport

	loadEvidence(t, model)
	loadEvidence(t, model)

	if !slices.Equal(reports.reads, []string{finished.SessionID}) {
		t.Fatalf("reports read = %v, want only the finished agent's, once", reports.reads)
	}

	selectInboxRow(t, model, "fresh")

	frame := stripANSI(model.renderFrame())
	if !strings.Contains(frame, "2 ev") {
		t.Fatalf("frame lacks the evidence count:\n%s", frame)
	}

	runHandler(t, model, model.invokeAction(action.InboxEvidence.ID, action.Values{}))

	if model.menu == nil || len(model.menu.entries) != 2 ||
		model.menu.entries[0].label != "shots/login.png" {
		t.Fatalf("evidence menu = %+v, want the two items", model.menu)
	}

	model.sessions[0].Agents[0].StatusSince = time.Now()
	refreshInbox(model)
	loadEvidence(t, model)

	if len(reports.reads) != 2 {
		t.Fatalf("reports read = %v, want the report read again after a new turn", reports.reads)
	}
}

func TestInboxTriesAnUnreadableReportAgainOnlyAfterTheNextTurn(t *testing.T) {
	finished := inboxTestAgent("fresh", "%1", session.AgentStatusIdle, time.Now().Add(-time.Minute))
	finished.SessionPath = "/history/fresh.jsonl"

	model := newInboxTestModel(t, nil, []session.AgentSession{finished})
	reports := &fakeReports{reports: nil, err: errTranscriptUnreadable}
	dependenciesForTest(model).LastReport = reports.LastReport

	loadEvidence(t, model)
	loadEvidence(t, model)

	if len(reports.reads) != 1 {
		t.Fatalf("reports read = %v, want one attempt for the turn", reports.reads)
	}

	model.sessions[0].Agents[0].StatusSince = time.Now()
	refreshInbox(model)
	loadEvidence(t, model)

	if len(reports.reads) != 2 {
		t.Fatalf("reports read = %v, want another attempt after a new turn", reports.reads)
	}
}

type fakeRemoteOpener struct {
	calls []struct {
		connectionID string
		target       string
	}
	err error
}

func (opener *fakeRemoteOpener) OpenRemote(
	_ context.Context,
	connectionID string,
	target string,
) error {
	opener.calls = append(opener.calls, struct {
		connectionID string
		target       string
	}{connectionID: connectionID, target: target})

	return opener.err
}

func TestInboxReadsAndOpensRemoteAgentEvidence(t *testing.T) {
	model, remoteAgent := remoteEvidenceModel(t)
	reports := &fakeReports{reports: map[string]string{
		remoteAgent.SessionID: "Done.\n\n**Evidence**\n- `shots/proof.png`\n",
	}}
	opener := &fakeRemoteOpener{}
	dependenciesForTest(model).LastReport = reports.LastReport
	dependenciesForTest(model).OpenRemote = opener.OpenRemote
	loadEvidence(t, model)

	if !slices.Equal(reports.reads, []string{remoteAgent.SessionID}) {
		t.Fatalf("reports read = %v, want remote agent report read once", reports.reads)
	}

	updateTestModel(t, model, openFirstEvidence(t, model, "there")())

	wantTarget := remoteAgent.CWD + "/shots/proof.png"
	if len(opener.calls) != 1 || opener.calls[0].connectionID != inboxTestHost ||
		opener.calls[0].target != wantTarget {
		t.Fatalf(
			"remote opener calls = %+v, want (%q, %q)",
			opener.calls,
			inboxTestHost,
			wantTarget,
		)
	}
}

func TestInboxRefusesRemoteEvidenceFileWithoutRemoteService(t *testing.T) {
	model, remoteAgent := remoteEvidenceModel(t)
	reports := &fakeReports{reports: map[string]string{
		remoteAgent.SessionID: "Done.\n\n**Evidence**\n- `shots/proof.png`\n",
	}}
	dependenciesForTest(model).LastReport = reports.LastReport
	loadEvidence(t, model)

	model.deps.Remote = nil
	model.execRunner = func(command *exec.Cmd, _ func(error) tea.Msg) tea.Cmd {
		t.Fatalf("remote evidence ran local opener %v", command.Args)

		return nil
	}

	msg := openFirstEvidence(t, model, "there")()

	opened, ok := msg.(openedMsg)
	if !ok || !errors.Is(opened.err, errRemoteOpenUnavailable) {
		t.Fatalf("opening remote evidence without remote service = %#v, want unavailable", msg)
	}

	updateTestModel(t, model, msg)

	if model.statusLevel != statusError || !strings.HasPrefix(model.statusMessage, "Open failed") {
		t.Fatalf("status = %q (%v), want open failure", model.statusMessage, model.statusLevel)
	}
}

func remoteEvidenceModel(t *testing.T) (*Model, session.AgentSession) {
	t.Helper()

	cfg := config.DefaultConfig()
	cfg.Remote.Enabled = true
	cfg.Remote.Connections = []config.RemoteConnectionConfig{
		{ID: inboxTestHost, Host: inboxTestHost},
	}

	remoteAgent := inboxTestAgent("there", "%1", session.AgentStatusIdle, time.Now())
	remoteAgent.SessionPath = "/history/there.jsonl"

	model := loaderTestModel(t, cfg, Dependencies{})
	model.handleRemoteCatalog(remoteCatalogMsg{catalog: RemoteCatalog{
		GeneratedAt: time.Now(),
		Connections: []RemoteConnection{
			{
				ID:        inboxTestHost,
				Label:     inboxTestHost,
				Connected: true,
				LastSeen:  time.Now(),
				Sessions: []session.Session{
					{
						ID:         "$1",
						Name:       "shop",
						Kind:       session.KindLive,
						AgentTotal: 1,
						Agents:     []session.AgentSession{remoteAgent},
					},
				},
			},
		},
	}})
	model.displayMode = displayModeInbox
	refreshInbox(model)

	return model, remoteAgent
}

func openFirstEvidence(t *testing.T, model *Model, row string) tea.Cmd {
	t.Helper()

	selectInboxRow(t, model, row)
	runHandler(t, model, model.invokeAction(action.InboxEvidence.ID, action.Values{}))

	if model.menu == nil || len(model.menu.entries) != 1 {
		t.Fatalf("evidence menu = %+v, want 1 item", model.menu)
	}

	_, cmd := model.menu.entries[0].run()
	if cmd == nil {
		t.Fatal("opening evidence returned nil command")
	}

	return cmd
}

func TestInboxSkipsRemoteEvidenceWhenRemoteDisabled(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Remote.Enabled = false

	remoteAgent := inboxTestAgent("there", "%1", session.AgentStatusIdle, time.Now())
	remoteAgent.Host = inboxTestHost
	remoteAgent.SessionPath = "/history/there.jsonl"

	model := newInboxTestModel(t, nil, []session.AgentSession{remoteAgent})
	model.config = cfg

	if model.evidenceWanted(remoteAgent) {
		t.Fatal("evidenceWanted() = true for remote agent while remote is disabled")
	}
}

func closedTestItem(id string, conversation string, turnAt time.Time) work.Item {
	item := work.EmptyItem()
	item.ID = id
	item.Harness = inboxTestHarness
	item.Conversation = conversation
	item.Resume = []string{"claude", "--resume", conversation}
	item.Title = "closed " + id
	item.Directory = "/work/api"
	item.Project = "/work/api"
	item.TurnAtUnix = turnAt.Unix()

	return item
}

func TestInboxListsARecordedConversationOnlyAfterItsAgentCloses(t *testing.T) {
	running := inboxTestAgent("running", "%1", session.AgentStatusIdle, time.Now())
	model := newInboxTestModel(t, nil, []session.AgentSession{running})
	model.work = []work.Item{
		closedTestItem("w1", running.SessionID, time.Now()),
		closedTestItem("w2", "conversation-gone", time.Now()),
	}
	refreshInbox(model)

	assertInboxRows(t, model, map[string][]string{
		config.InboxReady:  {"running"},
		config.InboxClosed: {"closed w2"},
	})
}

func TestInboxLeavesOutFinishedAndTaskConversations(t *testing.T) {
	model := newInboxTestModel(t, nil, nil)
	finished := closedTestItem("w1", "conversation-finished", time.Now())
	finished.FinishedAtUnix, finished.FinishedBy = time.Now().Unix(), work.FinishReasonByPR
	ofTask := closedTestItem("w3", "conversation-task", time.Now())
	ofTask.Task = "t1"
	model.work = []work.Item{
		finished,
		closedTestItem("w2", "conversation-open", time.Now()),
		ofTask,
	}
	refreshInbox(model)

	assertInboxRows(t, model, map[string][]string{config.InboxClosed: {"closed w2"}})
}

func recordingDispatcher(model *Model, dispatched *action.Invocation) {
	inboxState := model.deps.Inbox
	model.deps = testServices(
		Dependencies{RunAction: func(_ context.Context, invocation action.Invocation) (any, error) {
			*dispatched = invocation

			return action.ChangedWork{Item: "w1"}, nil
		}},
	)
	model.deps.Inbox = inboxState
}

func TestFinishOnAClosedConversationFinishesItOnItsMachine(t *testing.T) {
	var dispatched action.Invocation

	model := newInboxTestModel(t, nil, nil)
	recordingDispatcher(model, &dispatched)
	model.work = []work.Item{closedTestItem("w1", "conversation-one", time.Now())}
	refreshInbox(model)
	selectInboxRow(t, model, "closed w1")

	runHandler(t, model, model.invokeAction(action.InboxFinish.ID, action.Values{}))

	input, ok := dispatched.Input.(action.ChangeWork)
	if dispatched.Action != action.AgentFinish.ID || !ok || input.Item != "w1" ||
		dispatched.At != action.Local() {
		t.Fatalf("dispatched %+v, want agent.finish of w1 on this machine", dispatched)
	}
}

func TestFinishOnATaskRowFinishesTheTask(t *testing.T) {
	model := newInboxTestModel(
		t,
		[]task.Live{inboxTestLive(inboxTestRecord("feature", task.StateActive), "%9")},
		nil,
	)
	selectInboxRow(t, model, "feature")

	runHandler(t, model, model.invokeAction(action.InboxFinish.ID, action.Values{}))

	if model.pending == nil || model.pending.entry.Describe().ID != action.TaskFinish.ID {
		t.Fatalf("pending = %+v, want task.finish waiting for confirmation", model.pending)
	}
}

func TestPinnedRowsComeFirstAndStayAmongTheShownClosedRows(t *testing.T) {
	now := time.Now()
	model := newInboxTestModel(t, nil, nil)
	model.config.Inbox.ClosedShown = 2

	pinned := closedTestItem("w1", "conversation-w1", now.Add(-time.Hour))
	pinned.PinnedAtUnix = now.Unix()
	model.work = []work.Item{
		pinned,
		closedTestItem("w2", "conversation-w2", now),
		closedTestItem("w3", "conversation-w3", now.Add(-time.Minute)),
	}
	refreshInbox(model)

	assertInboxRows(
		t,
		model,
		map[string][]string{config.InboxClosed: {"closed w1", "closed w2", "1 more"}},
	)
}

func TestUnlinkOffersTheLinkedPullRequestsWhenThereAreSeveral(t *testing.T) {
	var dispatched action.Invocation

	model := newInboxTestModel(t, nil, nil)
	recordingDispatcher(model, &dispatched)

	linked := closedTestItem("w1", "conversation-one", time.Now())
	linked.PRs = []work.PRLink{
		{Number: 4, State: task.PRMerged, URL: "", Issues: []int{}, Source: work.LinkSourceBranch},
		{Number: 9, State: task.PROpen, URL: "", Issues: []int{}, Source: work.LinkSourceUser},
	}
	model.work = []work.Item{linked}
	refreshInbox(model)
	selectInboxRow(t, model, "closed w1")

	runHandler(t, model, model.invokeAction(action.InboxUnlink.ID, action.Values{}))

	if model.menu == nil || len(model.menu.entries) != 2 || model.menu.entries[1].label != "#9" {
		t.Fatalf("menu = %+v, want #4 merged and #9", model.menu)
	}

	runHandler(t, model, model.runMenuEntry(1))

	if input, ok := dispatched.Input.(action.ChangeWork); dispatched.Action != action.AgentUnlink.ID ||
		!ok ||
		input.PR != 9 {
		t.Fatalf("dispatched %+v, want agent.unlink of #9", dispatched)
	}
}

func TestMarkingAClosedConversationUnseenAndSeenAsksItsMachine(t *testing.T) {
	var dispatched action.Invocation

	model := newInboxTestModel(t, nil, nil)
	recordingDispatcher(model, &dispatched)
	model.work = []work.Item{closedTestItem("w1", "conversation-one", time.Now())}
	refreshInbox(model)
	selectInboxRow(t, model, "closed w1")

	runHandler(t, model, model.invokeAction(action.InboxSeen.ID, action.Values{}))

	if dispatched.Action != "" || !strings.Contains(model.statusMessage, errAlreadySeen.Error()) {
		t.Fatalf(
			"seen on a seen row dispatched %q with status %q, want only an error",
			dispatched.Action,
			model.statusMessage,
		)
	}

	runHandler(t, model, model.invokeAction(action.InboxUnseen.ID, action.Values{}))

	input, ok := dispatched.Input.(action.ChangeWork)
	if dispatched.Action != action.AgentUnseen.ID || !ok || input.Item != "w1" ||
		dispatched.At != action.Local() {
		t.Fatalf("dispatched %+v, want agent.unseen of w1 on this machine", dispatched)
	}

	if _, marked := model.inbox.FindUnseen("/" + inboxTestHarness + "/conversation-one"); marked {
		t.Fatal("unseen mark was kept in the local inbox state")
	}

	model.work[0].UnseenAtUnix = time.Now().Unix()
	refreshInbox(model)
	assertInboxRows(t, model, map[string][]string{config.InboxReady: {"closed w1"}})
	selectInboxRow(t, model, "closed w1")

	runHandler(t, model, model.invokeAction(action.InboxSeen.ID, action.Values{}))

	if dispatched.Action != action.AgentSeen.ID {
		t.Fatalf("dispatched %+v, want agent.seen", dispatched)
	}
}

func TestMarkingARemoteClosedConversationUnseenGoesToItsMachine(t *testing.T) {
	var dispatched action.Invocation

	cfg := config.DefaultConfig()
	cfg.Remote.Enabled = true
	cfg.Remote.Connections = []config.RemoteConnectionConfig{
		{ID: inboxTestHost, Host: inboxTestHost},
	}
	cfg.Inbox.Collapsed = nil

	model := loaderTestModel(t, cfg, Dependencies{})
	recordingDispatcher(model, &dispatched)
	model.handleRemoteCatalog(remoteCatalogMsg{catalog: RemoteCatalog{
		GeneratedAt: time.Now(),
		Connections: []RemoteConnection{{
			ID: inboxTestHost, Label: inboxTestHost, Connected: true, LastSeen: time.Now(),
			Work: []work.Item{closedTestItem("w1", "conversation-one", time.Now())},
		}},
	}})
	model.displayMode = displayModeInbox
	refreshInbox(model)
	selectInboxRow(t, model, "closed w1")

	runHandler(t, model, model.invokeAction(action.InboxUnseen.ID, action.Values{}))

	if dispatched.Action != action.AgentUnseen.ID || dispatched.At != action.Peer(inboxTestHost) {
		t.Fatalf("dispatched %+v, want agent.unseen on devbox", dispatched)
	}
}

func finishedTestItem(id string, turnAt time.Time) work.Item {
	item := closedTestItem(id, "conversation-"+id, turnAt)
	item.FinishedAtUnix, item.FinishedBy = turnAt.Unix(), work.FinishReasonByUser

	return item
}

func TestFinishedConversationsAreListedWhenTheirSectionIsConfigured(t *testing.T) {
	model := newInboxTestModel(t, nil, nil)
	ofTask := finishedTestItem("w3", time.Now())
	ofTask.Task = "t1"
	model.work = []work.Item{
		finishedTestItem("w1", time.Now()),
		closedTestItem("w2", "conversation-w2", time.Now()),
		ofTask,
	}

	model.config.Inbox.Sections = append(config.InboxSections(), config.InboxArchived)
	refreshInbox(model)

	assertInboxRows(t, model, map[string][]string{
		config.InboxClosed:   {"closed w2"},
		config.InboxArchived: {"closed w1"},
	})
}

func TestFinishedRowsCollapseApartFromClosedRows(t *testing.T) {
	now := time.Now()
	model := newInboxTestModel(t, nil, nil)

	model.config.Inbox.Sections = append(config.InboxSections(), config.InboxArchived)
	model.config.Inbox.ClosedShown = 1

	unseen := closedTestItem("w3", "conversation-w3", now.Add(-time.Hour))
	unseen.UnseenAtUnix = now.Unix()
	model.work = []work.Item{
		closedTestItem("w1", "conversation-w1", now.Add(-time.Minute)),
		closedTestItem("w2", "conversation-w2", now),
		unseen,
		closedTestItem("w4", "conversation-w4", now.Add(-2*time.Hour)),
		finishedTestItem("f1", now.Add(-time.Minute)),
		finishedTestItem("f2", now),
		finishedTestItem("f3", now.Add(-time.Hour)),
	}
	refreshInbox(model)

	assertInboxRows(t, model, map[string][]string{
		config.InboxReady:    {"closed w3"},
		config.InboxClosed:   {"closed w2", "2 more"},
		config.InboxArchived: {"closed f2", "2 more"},
	})

	model.config.Inbox.Sections = []string{config.InboxArchived, config.InboxClosed}
	refreshInbox(model)
	selectInboxRow(t, model, "2 more")
	runHandler(t, model, model.handleEnter())

	assertInboxRows(t, model, map[string][]string{
		config.InboxClosed:   {"closed w2", "2 more"},
		config.InboxArchived: {"closed f2", "closed f1", "closed f3"},
	})
}

func TestEnterOnAFinishedConversationResumesItAndItsMenuOffersNoFinishOrSnooze(t *testing.T) {
	var dispatched action.Invocation

	model := newInboxTestModel(t, nil, nil)
	inboxState := model.deps.Inbox
	model.deps = testServices(
		Dependencies{RunAction: func(_ context.Context, invocation action.Invocation) (any, error) {
			dispatched = invocation

			return action.ResumedAgent{
				Item:    "w1",
				Session: testLiveRef("$2", "api"),
				Pane:    "%9",
			}, nil
		}},
	)
	model.deps.Inbox = inboxState

	model.config.Inbox.Sections = append(config.InboxSections(), config.InboxArchived)
	model.config.Menu.Agent = []string{
		config.MenuGo,
		config.MenuSnooze,
		config.MenuPin,
		config.MenuFinish,
		config.MenuUnseen,
	}
	model.work = []work.Item{finishedTestItem("w1", time.Now())}
	refreshInbox(model)
	selectInboxRow(t, model, "closed w1")

	runHandler(t, model, model.openRowMenu())

	labels := make([]string, 0, len(model.menu.entries))
	for _, entry := range model.menu.entries {
		labels = append(labels, entry.label)
	}

	if !slices.Equal(labels, []string{"open", config.MenuPin, config.MenuUnseen}) {
		t.Fatalf("menu = %q, want open, pin and unseen", labels)
	}

	updateTestModel(t, model, keyCode(tea.KeyEscape))
	runHandler(t, model, model.handleEnter())

	if input, ok := dispatched.Input.(action.ResumeAgent); dispatched.Action != action.AgentResume.ID ||
		!ok ||
		input.Item != "w1" {
		t.Fatalf("dispatched %+v, want agent.resume of w1", dispatched)
	}
}

func TestATaskRowShowsOnlyItsLedgerPullRequestAndRefusesLinking(t *testing.T) {
	var dispatched action.Invocation

	record := inboxTestRecord("t1", task.StateActive)
	record.PR = task.PullRequest{Number: 42, State: task.PRMerged, URL: ""}
	model := newInboxTestModel(t, []task.Live{inboxTestLive(record, "%1")}, nil)
	recordingDispatcher(model, &dispatched)

	ofTask := closedTestItem("w1", "conversation-one", time.Now())
	ofTask.Task = "t1"
	ofTask.PRs = []work.PRLink{
		{
			Number:        7,
			State:         task.PROpen,
			URL:           "",
			Issues:        []int{3},
			Source:        work.LinkSourceUser,
			CreatedAtUnix: 0,
			EndedAtUnix:   0,
		},
	}
	model.work = []work.Item{ofTask}
	model.width, model.height = 160, 30
	refreshInbox(model)
	selectInboxRow(t, model, "t1")

	frame := stripANSI(model.renderFrame())
	if !strings.Contains(frame, "#42 merged") || strings.Contains(frame, "#7") {
		t.Fatalf("frame does not show only the task's PR #42:\n%s", frame)
	}

	runHandler(t, model, model.invokeAction(action.InboxUnlink.ID, action.Values{}))

	if dispatched.Action != "" || !strings.Contains(model.statusMessage, errTaskPR.Error()) {
		t.Fatalf(
			"unlink on a task row dispatched %q with status %q, want only an error",
			dispatched.Action,
			model.statusMessage,
		)
	}
}

func TestEnterOnAClosedConversationResumesIt(t *testing.T) {
	var dispatched action.Invocation

	model := newInboxTestModel(t, nil, nil)
	inboxState := model.deps.Inbox
	model.deps = testServices(
		Dependencies{RunAction: func(_ context.Context, invocation action.Invocation) (any, error) {
			dispatched = invocation

			return action.ResumedAgent{
				Item:    "w1",
				Session: testLiveRef("$2", "api"),
				Pane:    "%9",
			}, nil
		}},
	)
	model.deps.Inbox = inboxState
	model.work = []work.Item{closedTestItem("w1", "conversation-one", time.Now())}
	refreshInbox(model)
	selectInboxRow(t, model, "closed w1")

	runHandler(t, model, model.handleEnter())

	input, ok := dispatched.Input.(action.ResumeAgent)
	if dispatched.Action != action.AgentResume.ID || !ok || input.Item != "w1" ||
		dispatched.At != action.Local() {
		t.Fatalf("dispatched %+v, want agent.resume of w1 on this machine", dispatched)
	}
}

func TestClosedConversationMenuOffersFinishAndPinInsteadOfSnooze(t *testing.T) {
	model := newInboxTestModel(t, nil, nil)
	model.work = []work.Item{closedTestItem("w1", "conversation-one", time.Now())}
	refreshInbox(model)
	selectInboxRow(t, model, "closed w1")
	model.config.Menu.Agent = []string{
		config.MenuGo,
		config.MenuSnooze,
		config.MenuPin,
		config.MenuUnpin,
		config.MenuFinish,
	}

	runHandler(t, model, model.openRowMenu())

	labels := make([]string, 0, len(model.menu.entries))
	for _, entry := range model.menu.entries {
		labels = append(labels, entry.label)
	}

	if !slices.Equal(labels, []string{"open", config.MenuPin, config.MenuFinish}) {
		t.Fatalf("menu = %q, want open, pin and finish", labels)
	}
}

func TestAProjectShowsItsNewestClosedRowsAndExpandsTheRest(t *testing.T) {
	now := time.Now()
	model := newInboxTestModel(t, nil, nil)
	model.config.Inbox.ClosedShown = 3

	for index := range 5 {
		id := "w" + strconv.Itoa(index+1)
		model.work = append(
			model.work,
			closedTestItem(id, "conversation-"+id, now.Add(time.Duration(index)*time.Minute)),
		)
	}

	refreshInbox(model)

	assertInboxRows(
		t,
		model,
		map[string][]string{config.InboxClosed: {"closed w5", "closed w4", "closed w3", "2 more"}},
	)

	selectInboxRow(t, model, "2 more")
	runHandler(t, model, model.handleEnter())

	assertInboxRows(t, model, map[string][]string{
		config.InboxClosed: {"closed w5", "closed w4", "closed w3", "closed w2", "closed w1"},
	})
}

func TestCollapsedSectionShowsItsCountUntilEnterOpensIt(t *testing.T) {
	now := time.Now()
	model := newInboxTestModel(
		t,
		nil,
		[]session.AgentSession{inboxTestAgent("fresh", "%1", session.AgentStatusIdle, now)},
	)
	model.config.Inbox.Collapsed = []string{config.InboxClosed}
	model.config.Inbox.ClosedShown = 1
	model.work = []work.Item{
		closedTestItem("w1", "conversation-one", now),
		closedTestItem("w2", "conversation-two", now.Add(-time.Minute)),
		closedTestItem("w3", "conversation-three", now.Add(-2*time.Minute)),
	}
	refreshInbox(model)
	model = updateTestModel(t, model, tea.WindowSizeMsg{Width: 100, Height: 30})

	assertInboxRows(t, model, map[string][]string{config.InboxReady: {"fresh"}})

	if !strings.Contains(stripANSI(model.View().Content), "Closed (3)") {
		t.Fatalf("view does not show the collapsed heading:\n%s", stripANSI(model.View().Content))
	}

	updateTestModel(t, model, keyCode(tea.KeyDown))
	updateTestModel(t, model, keyCode(tea.KeyEnter))

	assertInboxRows(
		t,
		model,
		map[string][]string{
			config.InboxReady:  {"fresh"},
			config.InboxClosed: {"closed w1", "2 more"},
		},
	)

	if found, ok := model.selectedInboxItem(); !ok || found.work.ID != "w1" {
		t.Fatalf("selected after opening = %q/%v, want w1", found.work.ID, ok)
	}
}

func TestSearchFindsRowsInACollapsedSection(t *testing.T) {
	now := time.Now()
	model := newInboxTestModel(t, nil, nil)
	model.config.Inbox.Collapsed = []string{config.InboxClosed}
	model.work = []work.Item{
		closedTestItem("w1", "conversation-one", now),
		closedTestItem("w2", "conversation-two", now),
	}
	refreshInbox(model)
	model = updateTestModel(t, model, tea.WindowSizeMsg{Width: 100, Height: 30})

	updateTestModel(t, model, keyText("w2"))

	assertInboxRows(t, model, map[string][]string{config.InboxClosed: {"closed w2"}})

	updateTestModel(t, model, keyCode(tea.KeyBackspace))
	updateTestModel(t, model, keyCode(tea.KeyBackspace))

	assertInboxRows(t, model, map[string][]string{})
}

func TestNewTaskOnATaskRowClosesThePickerForItsProject(t *testing.T) {
	model := newInboxTestModel(
		t,
		[]task.Live{inboxTestLive(inboxTestRecord("feature", task.StateActive), "%9")},
		nil,
	)
	selectInboxRow(t, model, "feature")

	_, cmd := model.invokeAction(action.InboxTask.ID, action.Values{})()

	result := model.Result()
	if result.Action != ExitActionOpenTaskProject || result.Project != "/work/api" || cmd == nil {
		t.Fatalf(
			"Result() = %+v, cmd = %v, want a task project at /work/api and the picker closing",
			result,
			cmd,
		)
	}

	if _, quit := cmd().(tea.QuitMsg); !quit {
		t.Fatal("the picker stays open, want it closed")
	}
}

func TestNewTaskIsUnavailableOnAConversationOutsideAProject(t *testing.T) {
	model := newInboxTestModel(t, nil, nil)
	loose := closedTestItem("w1", "conversation-loose", time.Now())
	loose.Project = ""
	model.work = []work.Item{loose}
	refreshInbox(model)
	selectInboxRow(t, model, "closed w1")

	_, cmd := model.invokeAction(action.InboxTask.ID, action.Values{})()

	if result := model.Result(); result.Action != ExitActionNone || cmd != nil {
		t.Fatalf(
			"Result() = %+v, cmd = %v, want no follow-up and the picker open",
			result,
			cmd,
		)
	}
}
