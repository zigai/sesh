package tui

import (
	"context"
	"errors"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/session"
)

var (
	errSelectedAgentPaneMissing = errors.New("selected agent has no live tmux pane")
	errRemoteActionUnsupported  = errors.New("remote sessions are read-only in this build")
)

func (m *Model) runLiveSessionAction(target session.Session) tea.Cmd {
	if m.mode == modePopup {
		return func() tea.Msg {
			return sessionActionResultMsg{
				operation:      tuiOperationEnterLiveSession,
				err:            nil,
				sessionName:    target.Name,
				target:         target,
				exit:           Result{Action: ExitActionSwitchSession, Target: target},
				quit:           true,
				statePersisted: false,
				agentView:      nil,
			}
		}
	}

	ctx := m.operationContext()
	sessions := m.deps.Sessions

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		exit, err := sessions.PrepareEntry(ctx, target)
		if err != nil {
			return sessionActionResultMsg{
				operation: tuiOperationEnterLiveSession,
				err: oops.In("tui").
					With("operation", "enter_live_session", "action", "enter_live").
					Wrap(err),
				sessionName:    target.Name,
				target:         target,
				exit:           Result{Action: ExitActionNone},
				quit:           false,
				statePersisted: false,
				agentView:      nil,
			}
		}

		return sessionActionResultMsg{
			operation:      tuiOperationEnterLiveSession,
			err:            nil,
			sessionName:    target.Name,
			target:         target,
			exit:           exit,
			quit:           true,
			statePersisted: false,
			agentView:      nil,
		}
	}
}

func (m *Model) runAgentSessionAction(target session.Session, agent session.AgentSession) tea.Cmd {
	sessionName := target.Name

	if agent.PaneID == "" {
		return func() tea.Msg {
			return sessionActionResultMsg{
				operation:      tuiOperationActivateAgentPane,
				err:            errSelectedAgentPaneMissing,
				sessionName:    sessionName,
				target:         target,
				exit:           Result{Action: ExitActionNone},
				quit:           false,
				statePersisted: false,
				agentView:      nil,
			}
		}
	}

	if m.mode == modePopup {
		return func() tea.Msg {
			return sessionActionResultMsg{
				operation:   tuiOperationActivateAgentPane,
				err:         nil,
				sessionName: sessionName,
				target:      target,
				exit: Result{
					Action: ExitActionSwitchSession,
					Target: target,
					PaneID: agent.PaneID,
				},
				quit:           true,
				statePersisted: false,
				agentView:      nil,
			}
		}
	}

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		if err := m.deps.Sessions.ActivatePane(
			m.operationContext(),
			target,
			agent.PaneID,
		); err != nil {
			return sessionActionResultMsg{
				operation:      tuiOperationActivateAgentPane,
				err:            err,
				sessionName:    sessionName,
				target:         target,
				exit:           Result{Action: ExitActionNone},
				quit:           false,
				statePersisted: false,
				agentView:      nil,
			}
		}

		view := &agentViewStateUpdate{identity: target.HistoryIdentity(), paneID: agent.PaneID}
		if err := m.persistSessionState(m.operationContext(), target, view); err != nil {
			return sessionActionResultMsg{
				operation: tuiOperationActivateAgentPane,
				err: oops.In("tui").
					With("operation", "save_state", "action", "activate_agent_pane").
					Wrap(err),
				sessionName:    sessionName,
				target:         target,
				exit:           Result{Action: ExitActionNone},
				quit:           false,
				statePersisted: false,
				agentView:      nil,
			}
		}

		return sessionActionResultMsg{
			operation:      tuiOperationActivateAgentPane,
			err:            nil,
			sessionName:    sessionName,
			target:         target,
			exit:           Result{Action: ExitActionNone},
			quit:           true,
			statePersisted: true,
			agentView:      view,
		}
	}
}

func (m *Model) persistSessionState(
	ctx context.Context,
	target session.Session,
	agentView *agentViewStateUpdate,
) error {
	identity := target.HistoryIdentity()

	if err := m.saveState(ctx, func(current *session.State) {
		current.RecordSwitch(identity)

		if agentView != nil {
			current.RecordAgentView(agentView.identity, agentView.paneID)
		}
	}); err != nil {
		return oops.In("tui").With("operation", "save_state").Wrap(err)
	}

	return nil
}

func (m *Model) logSessionActionResult(msg sessionActionResultMsg) {
	if msg.err != nil {
		if outcomeLogged(msg.err) {
			return
		}

		logTUIFailure(m.operationContext(), msg.operation, msg.err)

		return
	}

	if m.mode == modePopup && msg.exit.Action == ExitActionSwitchSession {
		switch msg.operation {
		case tuiOperationEnterLiveSession, tuiOperationActivateAgentPane:
			return
		case tuiOperationLoadCatalog,
			tuiOperationLoadRemoteCatalog,
			tuiOperationLoadOriginSessions,
			tuiOperationLoadAgentSummaries,
			tuiOperationRestoreSavedSession,
			tuiOperationCreateSession,
			tuiOperationRenameSession,
			tuiOperationKillSession,
			tuiOperationDeleteSession,
			tuiOperationResolveWorkingDirectory,
			tuiOperationSaveState,
			tuiOperationSnapshotSession,
			tuiOperationRunAction,
			tuiOperationCustomFieldRun,
			tuiOperationSaveInbox,
			tuiOperationOpen,
			tuiOperationLoadEvidence,
			tuiOperationLoadTasks,
			tuiOperationLoadWork,
			tuiOperationLoadInbox,
			tuiOperationSyncTasks,
			tuiOperationSyncWork,
			tuiOperationLoadPaneLocations,
			tuiOperationSuggestPaths:
		}
	}

	logTUIEvent(m.operationContext(), msg.operation, tuiLogOutcomeSuccess)
}

func (m *Model) handleSessionActionResult(msg sessionActionResultMsg) (tea.Model, tea.Cmd) {
	if msg.exit.Action == ExitActionAttachLocal && msg.err == nil {
		m.result = msg.exit
		m.clearStatus()

		return m, tea.Quit
	}

	m.logSessionActionResult(msg)

	if msg.err != nil {
		m.setErrorStatusf("%v", msg.err)

		return m, nil
	}

	m.clearStatus()
	m.recordPersistedSessionState(msg)

	m.result = msg.exit

	if msg.quit && msg.exit.Action == ExitActionSwitchSession {
		return m, tea.Quit
	}

	if msg.target.Origin == session.OriginBridge && msg.quit {
		m.result = Result{Action: ExitActionDetachOrigin}
	}

	if msg.quit {
		return m, tea.Quit
	}

	return m, nil
}

func (m *Model) recordPersistedSessionState(msg sessionActionResultMsg) {
	if !msg.statePersisted || m.state == nil {
		return
	}

	m.state.RecordSwitch(msg.target.HistoryIdentity())

	if msg.agentView != nil {
		m.state.RecordAgentView(msg.agentView.identity, msg.agentView.paneID)
	}
}

func (m *Model) setErrorStatusf(format string, args ...any) {
	m.statusMessage = fmt.Sprintf(format, args...)
	m.statusLevel = statusError
}

func (m *Model) clearStatus() {
	m.statusMessage = ""
	m.statusLevel = statusNone
	m.statusBadgeHovered = false

	m.applyDegradedStatus()
}

func (m *Model) dismissStatus() {
	m.statusMessage = ""
	m.statusLevel = statusNone
	m.degradedSources = nil
	m.statusBadgeHovered = false
}

func (m *Model) handleEnter() func() (tea.Model, tea.Cmd) {
	if m.tabMove != nil {
		return m.confirmTabMove
	}

	if m.cursor >= len(m.filtered) {
		return nil
	}

	selectedSession := m.filtered[m.cursor]
	selected := m.selectedListRow()

	if m.displayMode == displayModeInbox {
		return m.handleInboxEnter(selected)
	}

	if selectedSession.Origin == session.OriginSSH {
		return m.handleRemoteEnter(selectedSession, selected)
	}

	if selected.isAgent() && selectedSession.Origin != session.OriginBridge {
		agent := selectedSession.Agents[selected.agentIndex]

		return func() (tea.Model, tea.Cmd) {
			cmd := m.runAgentSessionAction(selectedSession, agent)

			return m, cmd
		}
	}

	return m.openSession(selectedSession)
}

func (m *Model) openSession(target session.Session) func() (tea.Model, tea.Cmd) {
	switch target.Origin {
	case session.OriginSSH:
		return m.handleRemoteEnter(
			target,
			popupListRow{sessionIndex: 0, agentIndex: parentAgentIndex},
		)
	case session.OriginBridge:
		return m.runAction(action.SessionSwitch, action.SubjectOf(target), action.Values{})
	case session.OriginLocal:
	}

	return func() (tea.Model, tea.Cmd) {
		if target.Saved() {
			return m.runAction(action.SnapshotRestore, action.SubjectOf(target), action.Values{})()
		}

		cmd := m.runLiveSessionAction(target)

		return m, cmd
	}
}

func (m *Model) handleRemoteEnter(
	target session.Session,
	selectedRow popupListRow,
) func() (tea.Model, tea.Cmd) {
	if target.Saved() {
		return m.runAction(action.SnapshotRestore, action.SubjectOf(target), action.Values{})
	}

	paneID := ""
	if selectedRow.isAgent() && selectedRow.agentIndex < len(target.Agents) {
		paneID = target.Agents[selectedRow.agentIndex].PaneID
	}

	return m.attachRemote(target, paneID)
}

func (m *Model) attachRemote(target session.Session, paneID string) func() (tea.Model, tea.Cmd) {
	if m.deps.Remote == nil {
		return m.rejectRemoteAction("Enter")
	}

	return func() (tea.Model, tea.Cmd) {
		m.result = Result{Action: ExitActionAttachRemote, Target: target, PaneID: paneID}

		return m, tea.Quit
	}
}

func (m *Model) rejectRemoteAction(operation string) func() (tea.Model, tea.Cmd) {
	m.setErrorStatusf(
		"%s is not supported for remote sessions: %v",
		operation,
		errRemoteActionUnsupported,
	)

	return func() (tea.Model, tea.Cmd) { return m, nil }
}

func (m *Model) remoteStatusTickCommand() tea.Cmd {
	if !remoteSessionsEnabled(m.config, m.deps) {
		return nil
	}

	return tea.Tick(
		remoteStatusTickInterval,
		func(time.Time) tea.Msg { return remoteStatusTickMsg{now: time.Now()} },
	)
}

func (m *Model) handleRemoteStatusTick(now time.Time) {
	if !remoteSessionsEnabled(m.config, m.deps) || len(m.remoteCatalog.Connections) == 0 {
		return
	}

	statuses := make(map[string]session.RemoteStatus, len(m.remoteCatalog.Connections))
	for _, connection := range m.remoteCatalog.Connections {
		statuses[connection.ID] = remoteConnectionStatus(
			connection,
			m.config.Remote.StaleAfter,
			now,
		)
	}

	changed := false

	for index := range m.sessions {
		row := &m.sessions[index]
		if row.Origin != session.OriginSSH {
			continue
		}

		status, ok := statuses[row.RuntimeIdentity.ConnectionID]
		if !ok || row.RemoteStatus == status {
			continue
		}

		row.RemoteStatus = status
		changed = true
	}

	if !changed {
		return
	}

	selected := m.selectedSessionIdentity()
	m.refreshDisplaySessions()
	m.filterSessions()
	m.restoreSelectedSession(selected)
}
