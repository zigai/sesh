package tui

import (
	"fmt"

	"charm.land/lipgloss/v2"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/session"
)

const markedAgentGlyph = "✓ "

type agentMarkKey struct {
	session session.HistoryIdentity
	paneID  string
}

type batchActionResultMsg struct {
	request   pendingAction
	succeeded int
	failed    int
	firstErr  error
}

func (m *Model) toggleSelectedAgentMark() bool {
	if m.displayMode != displayModeAgents || m.tabMove != nil || m.cursor < 0 ||
		m.cursor >= len(m.filtered) {
		return false
	}

	row := m.selectedListRow()
	if !row.isAgent() {
		return false
	}

	target := m.filtered[row.sessionIndex]
	if row.agentIndex < 0 || row.agentIndex >= len(target.Agents) {
		return false
	}

	agent := target.Agents[row.agentIndex]
	if agent.PaneID == "" {
		return false
	}

	if m.markedAgents == nil {
		m.markedAgents = make(map[agentMarkKey]bool)
	}

	key := agentMarkKey{session: target.HistoryIdentity(), paneID: agent.PaneID}
	if m.markedAgents[key] {
		delete(m.markedAgents, key)
	} else {
		m.markedAgents[key] = true
	}

	m.moveSelectionByStep(1)

	return true
}

func (m *Model) isAgentMarked(row session.Session, agent session.AgentSession) bool {
	if m.displayMode != displayModeAgents || len(m.markedAgents) == 0 || agent.PaneID == "" {
		return false
	}

	return m.markedAgents[agentMarkKey{session: row.HistoryIdentity(), paneID: agent.PaneID}]
}

func (m *Model) clearAgentMarks() {
	clear(m.markedAgents)
}

func (m *Model) liveMarkedAgentCount() int {
	if m.displayMode != displayModeAgents || len(m.markedAgents) == 0 {
		return 0
	}

	count := 0

	for _, target := range m.sessions {
		ident := target.HistoryIdentity()
		for _, agent := range target.Agents {
			if agent.PaneID != "" &&
				m.markedAgents[agentMarkKey{session: ident, paneID: agent.PaneID}] {
				count++
			}
		}
	}

	return count
}

func (m *Model) markedAgentSubjects(descriptor action.Descriptor) []action.Subject {
	if m.displayMode != displayModeAgents || len(m.markedAgents) == 0 {
		return nil
	}

	subjects := make([]action.Subject, 0, len(m.markedAgents))

	for _, target := range m.sessions {
		ident := target.HistoryIdentity()
		for _, agent := range target.Agents {
			if agent.PaneID == "" ||
				!m.markedAgents[agentMarkKey{session: ident, paneID: agent.PaneID}] {
				continue
			}

			subject := action.SubjectOf(target)
			subject.Pane = agent.PaneID

			if m.actionAvailable(descriptor, subject) == nil {
				subjects = append(subjects, subject)
			}
		}
	}

	return subjects
}

func (m *Model) markedAgentsFooterBadge() (footerBadge, bool) {
	count := m.liveMarkedAgentCount()
	if count == 0 {
		return footerBadge{text: "", click: nil}, false
	}

	color := "#ffdd57"
	if m.config != nil && m.config.Theme.Secondary != "" {
		color = m.config.Theme.Secondary
	}

	text := lipgloss.NewStyle().
		Foreground(lipgloss.Color(color)).
		Bold(true).
		Render(fmt.Sprintf("%d marked", count))

	return footerBadge{
		text: text,
		click: func() {
			m.clearAgentMarks()
			m.clearStatus()
		},
	}, true
}

func (m *Model) agentRowPrefix(
	styles sessionRowStyles,
	row session.Session,
	agent session.AgentSession,
	hasAgent bool,
	selected bool,
) string {
	key := m.rowKey(row, agent, hasAgent)
	if !hasAgent || !m.isAgentMarked(row, agent) || key != "" {
		return rowPrefix(styles, key, selected)
	}

	color := "#ffdd57"
	if m.config != nil && m.config.Theme.Secondary != "" {
		color = m.config.Theme.Secondary
	}

	style := lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Bold(true)

	if selected {
		bg := "#2a2a2a"
		if m.config != nil && m.config.Theme.Selected != "" {
			bg = m.config.Theme.Selected
		}

		style = style.Background(lipgloss.Color(bg))
	}

	return style.Render(markedAgentGlyph)
}

func supportsBatchAgentAction(id action.ID) bool {
	return id == action.AgentStop.ID || id == action.AgentClose.ID
}
