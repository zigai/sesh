package tui

import (
	"maps"
	"slices"

	bubbleskey "charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/session"
)

func (m *Model) handleActionKeys(msg tea.KeyPressMsg) func() (tea.Model, tea.Cmd) {
	pressed := keyPressFromMsg(msg)

	keys := m.actionKeys()
	if handler, matched := m.handleDisplayActionKeys(pressed, keys); matched {
		return handler
	}

	switch {
	case bubbleskey.Matches(pressed, keys.enter):
		return m.handleEnter()

	case bubbleskey.Matches(pressed, keys.help):
		m.showHelp = true

		return func() (tea.Model, tea.Cmd) { return m, nil }
	}

	items := m.selectedMenuItems()
	if handler := m.handleProjectMenuKey(pressed, items); handler != nil {
		return handler
	}

	for _, bound := range m.viewActions(keys) {
		if bound.binding.Action == action.TaskRun.ID && items != nil {
			continue
		}

		if bubbleskey.Matches(pressed, bound.key) {
			return m.invokeAction(bound.binding.Action, bound.binding.Values)
		}
	}

	return m.handleSessionKey(pressed)
}

func (m *Model) handleProjectMenuKey(
	pressed keyPressSpec,
	items map[string]config.MenuItemConfig,
) func() (tea.Model, tea.Cmd) {
	for _, name := range slices.Sorted(maps.Keys(items)) {
		item := items[name]
		if item.Key != "" && keyPressSpec(config.PickerKeyName(item.Key)) == pressed {
			return m.invokeAction(action.TaskRun.ID, action.Values{"action": {name}})
		}
	}

	return nil
}

func (m *Model) handleDisplayActionKeys(
	pressed keyPressSpec,
	keys actionKeyMap,
) (func() (tea.Model, tea.Cmd), bool) {
	switch {
	case bubbleskey.Matches(pressed, keys.cycleMode):
		if m.cycleDisplayMode() {
			m.clearAgentMarks()
			m.clearStatus()

			return func() (tea.Model, tea.Cmd) {
				cmd := m.cycleDisplayModeCommand()

				return m, cmd
			}, true
		}

		return func() (tea.Model, tea.Cmd) { return m, nil }, true
	case bubbleskey.Matches(pressed, keys.agentSort):
		if m.cycleAgentSort() {
			m.clearStatus()

			return func() (tea.Model, tea.Cmd) {
				tickCmd := m.agentPositionTickCommand()

				return m, tickCmd
			}, true
		}

		return func() (tea.Model, tea.Cmd) { return m, nil }, true
	case bubbleskey.Matches(pressed, keys.inboxGroup) && m.displayMode == displayModeInbox:
		if m.cycleInboxGroup() {
			m.clearStatus()
		}

		return func() (tea.Model, tea.Cmd) { return m, nil }, true
	case pressed == "shift+tab" && m.displayMode == displayModeAgents:
		if m.toggleSelectedAgentMark() {
			m.clearStatus()
		}

		return func() (tea.Model, tea.Cmd) { return m, nil }, true
	case bubbleskey.Matches(pressed, keys.menu):
		if handler := m.openRowMenu(); handler != nil {
			m.anchorMenuAtSelection()

			return handler, true
		}

		return func() (tea.Model, tea.Cmd) { return m, nil }, true
	default:
		return nil, false
	}
}

func (m *Model) cycleDisplayModeCommand() tea.Cmd {
	candidates := []tea.Cmd{
		m.saveDisplayStateCommand(),
		m.loadAgentGitCommand(),
		m.loadGHCommand(),
		m.syncWorkCommand(),
		m.agentPositionTickCommand(),
	}

	commands := make([]tea.Cmd, 0, len(candidates))
	for _, cmd := range candidates {
		if cmd != nil {
			commands = append(commands, cmd)
		}
	}

	if len(commands) == 1 {
		return commands[0]
	}

	return tea.Batch(commands...)
}

func (m *Model) saveDisplayStateCommand() tea.Cmd {
	ctx := m.operationContext()
	mode := string(m.displayMode)

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		err := m.saveState(ctx, func(current *session.State) {
			current.PopupDisplayMode = mode
		})

		return stateUpdateResultMsg{err: err}
	}
}
