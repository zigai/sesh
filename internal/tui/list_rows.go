package tui

const (
	parentAgentIndex    = -1
	separatorAgentIndex = -2
)

const (
	listViewportFollowSelection listViewportPolicy = iota
	listViewportPreserveTop
)

type listViewportPolicy uint8

type popupListRow struct {
	sessionIndex int
	agentIndex   int
}

func (row popupListRow) isAgent() bool {
	return row.agentIndex >= 0
}

func (row popupListRow) isSeparator() bool {
	return row.agentIndex == separatorAgentIndex
}

func (row popupListRow) equal(other popupListRow) bool {
	return row.sessionIndex == other.sessionIndex && row.agentIndex == other.agentIndex
}

func (m *Model) selectedListRow() popupListRow {
	row := popupListRow{sessionIndex: m.cursor, agentIndex: parentAgentIndex}
	if !m.displayMode.tree() || m.cursor < 0 || m.cursor >= len(m.filtered) {
		return row
	}

	agents := m.filtered[m.cursor].Agents
	if len(agents) == 0 {
		return row
	}

	if m.agentCursor == parentAgentIndex &&
		(m.displayMode != displayModeInbox || m.tabMove != nil) {
		return row
	}

	row.agentIndex = m.agentCursor
	if row.agentIndex < 0 || row.agentIndex >= len(agents) {
		row.agentIndex = 0
	}

	return row
}

func (m *Model) selectListRow(row popupListRow) {
	if row.isSeparator() {
		return
	}

	m.cursor = row.sessionIndex
	m.listViewportPolicy = listViewportFollowSelection
	m.initialAgentSelectionPending = false

	m.agentCursor = parentAgentIndex
	if row.isAgent() {
		m.agentCursor = row.agentIndex
	}
}

func selectedVisualIndex(rows []popupListRow, selected popupListRow) int {
	for index, row := range rows {
		if row.equal(selected) {
			return index
		}
	}

	return -1
}

func (m *Model) popupListRows() []popupListRow {
	m.listRows = m.listRows[:0]

	if !m.displayMode.tree() {
		for sessionIndex := range m.filtered {
			m.listRows = append(m.listRows, popupListRow{
				sessionIndex: sessionIndex,
				agentIndex:   parentAgentIndex,
			})
		}

		return m.listRows
	}

	hasAgentSessions := false
	separatorInserted := false

	for sessionIndex, row := range m.filtered {
		if m.sessionSeparatorAt(sessionIndex, hasAgentSessions, separatorInserted) {
			m.listRows = append(m.listRows, popupListRow{
				sessionIndex: sessionIndex,
				agentIndex:   separatorAgentIndex,
			})
			if m.displayMode != displayModeInbox || !inboxSyntheticSession(row) {
				separatorInserted = true
			}
		}

		m.listRows = append(m.listRows, popupListRow{
			sessionIndex: sessionIndex,
			agentIndex:   parentAgentIndex,
		})

		for agentIndex := range row.Agents {
			m.listRows = append(m.listRows, popupListRow{
				sessionIndex: sessionIndex,
				agentIndex:   agentIndex,
			})
		}

		if len(row.Agents) > 0 {
			hasAgentSessions = true
		}
	}

	return m.listRows
}

func (m *Model) sessionSeparatorAt(index int, hasAgents bool, inserted bool) bool {
	if m.displayMode == displayModeAgents {
		return index > 0 &&
			(len(m.filtered[index-1].Agents) > 0) != (len(m.filtered[index].Agents) > 0)
	}

	row := m.filtered[index]
	if m.displayMode == displayModeInbox && inboxSyntheticSession(row) {
		return index > 0
	}

	return hasAgents && !inserted && len(row.Agents) == 0 &&
		(m.displayMode != displayModeInbox || (m.tabMove != nil && !inboxSyntheticSession(row)))
}

func (m *Model) popupSelectableRows() []popupListRow {
	m.selectableRows = m.selectableRows[:0]

	for sessionIndex, row := range m.filtered {
		if m.tabMove != nil {
			candidate := popupListRow{sessionIndex: sessionIndex, agentIndex: parentAgentIndex}
			if m.tabMoveDestination(candidate) {
				m.selectableRows = append(m.selectableRows, candidate)
			}

			continue
		}

		// Ordinary navigation in Agents view is confined to agent rows. Session
		// headings and empty sessions stay available to group navigation and mouse.
		if !m.displayMode.tree() || (m.displayMode != displayModeAgents && len(row.Agents) == 0) {
			m.selectableRows = append(m.selectableRows, popupListRow{
				sessionIndex: sessionIndex,
				agentIndex:   parentAgentIndex,
			})

			continue
		}

		for agentIndex := range row.Agents {
			m.selectableRows = append(m.selectableRows, popupListRow{
				sessionIndex: sessionIndex,
				agentIndex:   agentIndex,
			})
		}
	}

	return m.selectableRows
}

func (m *Model) rowSelectable(row popupListRow) bool {
	if m.tabMove != nil {
		return m.tabMoveDestination(row)
	}

	if row.isSeparator() {
		return false
	}

	if row.sessionIndex >= 0 && row.sessionIndex < len(m.filtered) {
		if !row.isAgent() {
			_, collapsed := m.collapsedSectionAt(row)

			return m.displayMode != displayModeInbox || collapsed
		}

		return row.agentIndex < len(m.filtered[row.sessionIndex].Agents)
	}

	return false
}

func (m *Model) selectedSelectableIndex(rows []popupListRow) int {
	return selectedVisualIndex(rows, m.selectedListRow())
}

func (m *Model) visibleListRows(height int) []popupListRow {
	rows := m.popupListRows()
	if len(rows) == 0 || height <= 0 {
		return nil
	}

	start := m.visibleListStart(rows, height)
	m.listTop = start
	end := min(start+height, len(rows))

	return rows[start:end]
}

func (m *Model) visibleListStart(rows []popupListRow, height int) int {
	if len(rows) == 0 || height <= 0 {
		return 0
	}

	maxTop := max(len(rows)-height, 0)

	start := min(max(m.listTop, 0), maxTop)
	if m.listViewportPolicy == listViewportPreserveTop {
		start = alignListStartToSelection(rows, start, height, m.selectedListRow())
		return min(max(start, 0), maxTop)
	}

	selected := m.selectedListRow()
	groupStart, groupEnd := selectedListRange(rows, selected)
	agentEnd := m.agentSectionEnd(rows)

	if agentEnd > 0 && groupEnd > 0 && groupEnd <= agentEnd {
		start = min(start, max(agentEnd-height, 0))
	}

	if groupStart >= 0 {
		start = alignListStartToGroup(start, height, groupStart, groupEnd)
	}

	start = alignListStartToSelection(rows, start, height, selected)

	parentMaxTop := maxTop
	if m.displayMode == displayModeAgents {
		parentMaxTop = max(agentEnd-height, 0)
	}

	start = alignListStartToParent(rows, start, height, groupEnd, m.cursor, parentMaxTop)

	return min(max(start, 0), maxTop)
}

func (m *Model) agentSectionEnd(rows []popupListRow) int {
	if m.displayMode != displayModeAgents {
		return len(rows)
	}

	for index, row := range rows {
		if row.isSeparator() {
			return index
		}

		if row.sessionIndex >= 0 && row.sessionIndex < len(m.filtered) &&
			len(m.filtered[row.sessionIndex].Agents) == 0 {
			return index
		}
	}

	return len(rows)
}

func alignListStartToSelection(
	rows []popupListRow,
	start int,
	height int,
	selected popupListRow,
) int {
	selectedIndex := selectedVisualIndex(rows, selected)
	if selectedIndex < 0 {
		return start
	}

	switch {
	case selectedIndex < start:
		return selectedIndex
	case selectedIndex >= start+height:
		return selectedIndex - height + 1
	default:
		return start
	}
}

func selectedListRange(rows []popupListRow, selected popupListRow) (int, int) {
	selectedIndex := selectedVisualIndex(rows, selected)
	if selectedIndex < 0 {
		return -1, -1
	}

	if selected.isAgent() {
		if selected.agentIndex == 0 && selectedIndex > 0 {
			parent := rows[selectedIndex-1]
			if !parent.isAgent() && parent.sessionIndex == selected.sessionIndex {
				return selectedIndex - 1, selectedIndex + 1
			}
		}

		return selectedIndex, selectedIndex + 1
	}

	return selectedGroupRange(rows, selected.sessionIndex)
}

func alignListStartToParent(
	rows []popupListRow,
	start int,
	height int,
	groupEnd int,
	selectedSession int,
	maxTop int,
) int {
	if start < 0 || start >= len(rows) || !rows[start].isAgent() ||
		rows[start].sessionIndex == selectedSession {
		return start
	}

	if parent := parentRowIndex(rows, start); parent >= 0 &&
		groupEnd > 0 && groupEnd <= parent+height {
		return parent
	}

	for index := start + 1; index < len(rows) && index <= maxTop; index++ {
		if !rows[index].isAgent() {
			return index
		}
	}

	return start
}

func parentRowIndex(rows []popupListRow, start int) int {
	sessionIndex := rows[start].sessionIndex

	for index := start - 1; index >= 0; index-- {
		if rows[index].sessionIndex != sessionIndex {
			return -1
		}

		if !rows[index].isAgent() {
			return index
		}
	}

	return -1
}

func alignListStartToGroup(start int, height int, groupStart int, groupEnd int) int {
	switch {
	case groupFullyVisible(start, height, groupStart, groupEnd):
		return start
	case groupEnd-groupStart <= height:
		if groupStart < start {
			return groupStart
		}

		return groupEnd - height
	case rangesOverlap(start, start+height, groupStart, groupEnd):
		return start
	case groupStart < start:
		return groupStart
	default:
		return groupStart
	}
}

func groupFullyVisible(start int, height int, groupStart int, groupEnd int) bool {
	return groupStart >= start && groupEnd <= start+height
}

func rangesOverlap(leftStart int, leftEnd int, rightStart int, rightEnd int) bool {
	return rightEnd > leftStart && rightStart < leftEnd
}

func selectedGroupRange(rows []popupListRow, sessionIndex int) (int, int) {
	start := -1

	for index, row := range rows {
		if row.sessionIndex == sessionIndex {
			if start < 0 {
				start = index
			}

			continue
		}

		if start >= 0 {
			return start, index
		}
	}

	if start < 0 {
		return -1, -1
	}

	return start, len(rows)
}
