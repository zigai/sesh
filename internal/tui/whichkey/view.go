package whichkey

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/zigai/sesh/internal/display"
	"github.com/zigai/sesh/internal/tui"
)

const (
	modeLabel         = "KEYS"
	minKeyColWidth    = 6
	maxKeyColWidth    = 18
	keyColMaxFraction = 3
	keyColGap         = "  "
	tabBarIndent      = "  "
	tabBarGap         = "  "
	frameLeftInset    = 2
	maxFooterHints    = 3
)

func (m *Model) render() string {
	if m.width < minFrameWidth || m.height < minFrameHeight {
		return display.Truncate(modeLabel, max(m.width, 0))
	}

	width := m.chrome.BodyWidth(m.width)
	lines := make([]string, 0, m.chrome.BodyHeight(m.height))
	lines = append(lines, m.chrome.InputBar(&m.input, width))
	lines = append(lines, m.renderTabBar(width))
	lines = append(lines, m.renderListRows(width, m.listHeight())...)

	if m.showDetailRow() {
		lines = append(lines, m.renderDetailRow(width))
	}

	lines = append(lines, m.renderFooter(width))

	return m.chrome.Frame(width, lines)
}

func (m *Model) tabSpans() []tabSpan {
	spans := make([]tabSpan, 0, len(m.tables))
	col := lipgloss.Width(tabBarIndent)

	for index, table := range m.tables {
		if index > 0 {
			col += lipgloss.Width(tabBarGap)
		}

		label := m.tabLabel(table)
		width := lipgloss.Width(label)
		spans = append(spans, tabSpan{table: table, start: col, end: col + width})
		col += width
	}

	return spans
}

func (m *Model) tabLabel(table string) string {
	if m.loading {
		return table
	}

	return fmt.Sprintf("%s %d", table, m.tabCounts[table])
}

func (m *Model) renderTabBar(width int) string {
	var out strings.Builder
	out.WriteString(tabBarIndent)

	for index, table := range m.tables {
		if index > 0 {
			out.WriteString(tabBarGap)
		}

		out.WriteString(m.chrome.Label(m.tabLabel(table), table == m.activeTable))
	}

	return m.chrome.Pad(out.String(), width)
}

func (m *Model) renderListRows(width int, height int) []string {
	lines := make([]string, 0, height)

	switch {
	case m.loading:
		lines = append(
			lines,
			m.chrome.Pad(tabBarIndent+m.chrome.Muted("Loading key bindings..."), width),
		)
	case m.err != nil:
		lines = append(
			lines,
			m.chrome.Pad(
				tabBarIndent+m.chrome.Error("Unable to load key bindings: "+m.err.Error()),
				width,
			),
		)
	case len(m.filtered) == 0:
		lines = append(
			lines,
			m.chrome.Pad(tabBarIndent+m.chrome.Muted("No matching key bindings"), width),
		)
	default:
		keyWidth := m.keyColumnWidth(width, height)

		for row := range height {
			index := m.listTop + row
			if index >= len(m.filtered) {
				lines = append(lines, m.chrome.Blank(width))

				continue
			}

			lines = append(
				lines,
				m.renderRow(m.filtered[index], index == m.cursor, width, keyWidth),
			)
		}

		return lines
	}

	for len(lines) < height {
		lines = append(lines, m.chrome.Blank(width))
	}

	return lines
}

func (m *Model) keyColumnWidth(width int, height int) int {
	minKey := min(minKeyColWidth, max(width-lipgloss.Width(keyColGap)-1, 1))
	limit := min(maxKeyColWidth, max(width/keyColMaxFraction, minKey))
	best := minKey

	end := min(m.listTop+height, len(m.filtered))
	for index := m.listTop; index < end; index++ {
		w := lipgloss.Width(m.filtered[index].Key)
		if w > best {
			best = w
		}
	}

	return min(best, limit)
}

func (m *Model) renderRow(binding Binding, selected bool, width int, keyWidth int) string {
	keyText := display.Truncate(binding.Key, keyWidth)
	keyText += strings.Repeat(" ", max(keyWidth-lipgloss.Width(keyText), 0))
	lead := []tui.Span{{Text: keyText + keyColGap, Role: tui.SpanSecondary}}

	var spans []tui.Span

	switch {
	case m.activeTable == AllTables && binding.Table != "":
		spans = []tui.Span{{Text: binding.Table, Role: tui.SpanMuted}}
	case binding.Repeat:
		spans = []tui.Span{{Text: "repeat", Role: tui.SpanMuted}}
	}

	return m.chrome.LeadRowSpans(lead, binding.Description, spans, selected, width)
}

func (m *Model) renderDetailRow(width int) string {
	if m.cursor < 0 || m.cursor >= len(m.filtered) {
		return m.chrome.Blank(width)
	}

	selected := m.filtered[m.cursor]
	prefix := tabBarIndent

	switch {
	case selected.Repeat:
		prefix += "[repeat] "
	case !selected.Runnable():
		prefix += "[view only] "
	}

	return m.chrome.Pad(m.chrome.Muted(prefix+selected.Command), width)
}

func (m *Model) renderFooter(width int) string {
	if m.status != "" {
		return m.chrome.Pad(tabBarIndent+m.chrome.Muted(m.status), width)
	}

	hints := make([]tui.Hint, 0, maxFooterHints)

	if m.cursor >= 0 && m.cursor < len(m.filtered) && m.filtered[m.cursor].Runnable() {
		hints = append(hints, tui.Hint{Key: "enter", Desc: "run"})
	}

	if len(m.tables) > 1 {
		hints = append(hints, tui.Hint{Key: "tab", Desc: "table"})
	}

	hints = append(hints, tui.Hint{Key: "esc", Desc: "close"})

	badge := modeLabel
	if len(m.filtered) > 0 {
		badge = fmt.Sprintf("%d/%d %s", m.cursor+1, len(m.filtered), modeLabel)
	}

	return m.chrome.Footer(hints, badge, width)
}
