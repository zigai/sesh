package whichkey

import (
	"context"
	"errors"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/rs/zerolog"
	"github.com/sahilm/fuzzy"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/tui"
)

const (
	minFrameWidth   = 16
	minFrameHeight  = 6
	wheelStepDelta  = 3
	maxQueryRunes   = 256
	tabBarRowY      = 2
	listTopRowY     = 3
	reservedRows    = 4
	compactMinBody  = 6
	compactReserved = 3
)

const (
	priorityPrefix     = 0
	priorityRoot       = 1
	priorityCopyModeVi = 2
	priorityCopyMode   = 3
	priorityOtherTable = 4
)

var errNilSource = errors.New("loading tmux key bindings: binding source is nil")

type Binding struct {
	Table       string
	Key         string
	Description string
	Command     string
	Repeat      bool
}

type Source interface {
	ListKeyBindings(ctx context.Context, table string) ([]Binding, error)
}

type tabSpan struct {
	table string
	start int
	end   int
}

type Model struct {
	chrome      tui.Chrome
	input       textinput.Model
	queryTable  string
	activeTable string
	tables      []string
	tabCounts   map[string]int
	source      Source
	lifecycle   *lifecycle
	bindings    []Binding
	filtered    []Binding
	cursor      int
	listTop     int
	loading     bool
	err         error
	status      string
	width       int
	height      int
	selected    Binding
	hasSelected bool
}

type keyLoadMsg struct {
	bindings []Binding
	err      error
}

func (b Binding) Runnable() bool {
	if strings.TrimSpace(b.Key) == "" || strings.TrimSpace(b.Command) == "" {
		return false
	}

	if isCopyModeTable(b.Table) || isMouseKey(b.Key) {
		return false
	}

	return true
}

func (b Binding) UnrunnableReason() string {
	switch {
	case isCopyModeTable(b.Table):
		return "Copy-mode bindings only run inside copy mode"
	case isMouseKey(b.Key):
		return "Mouse bindings cannot be run from the keyboard"
	default:
		return "This key binding cannot be run directly"
	}
}

func NewModel(ctx context.Context, cfg *config.Config, source Source, table string) *Model {
	if cfg == nil {
		cfg = config.DefaultConfig()
	}

	chrome := tui.NewChrome(cfg)
	input := chrome.NewTextInput()
	input.CharLimit = maxQueryRunes
	input.Focus()

	queryTable := strings.TrimSpace(table)
	activeTable := AllTables

	if queryTable != "" && !strings.EqualFold(queryTable, AllTables) {
		activeTable = queryTable
	}

	return &Model{
		chrome:      chrome,
		input:       input,
		queryTable:  queryTable,
		activeTable: activeTable,
		tables:      []string{activeTable},
		tabCounts:   map[string]int{},
		source:      source,
		lifecycle:   newLifecycle(ctx),
		bindings:    []Binding{},
		filtered:    []Binding{},
		cursor:      0,
		listTop:     0,
		loading:     false,
		err:         nil,
		status:      "",
		width:       0,
		height:      0,
		selected:    Binding{Table: "", Key: "", Description: "", Command: "", Repeat: false},
		hasSelected: false,
	}
}

func (m *Model) SetSize(width int, height int) {
	m.width = width
	m.height = height
	m.keepCursorVisible()
}

func (m *Model) Init() tea.Cmd {
	m.loading = true

	return tea.Batch(tea.RequestWindowSize, textinput.Blink, m.loadKeysCommand())
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.SetSize(msg.Width, msg.Height)

		return m, nil
	case keyLoadMsg:
		m.loading = false
		m.err = msg.err
		m.bindings = normalizeLoadedBindings(msg.bindings, m.queryTable)
		m.rebuildTables()
		m.filter()

		return m, nil
	case tea.KeyPressMsg:
		return m.handleKey(msg)
	case tea.MouseWheelMsg:
		m.handleWheel(msg.Mouse())

		return m, nil
	case tea.MouseClickMsg:
		return m.handleClick(msg.Mouse())
	}

	return m.updateInput(msg)
}

func (m *Model) View() tea.View {
	view := tea.NewView(m.render())
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion

	return view
}

func (m *Model) Close() {
	if m == nil || m.lifecycle == nil {
		return
	}

	m.lifecycle.Close()
}

func (m *Model) SelectedBinding() (Binding, bool) {
	if m == nil || !m.hasSelected {
		return Binding{Table: "", Key: "", Description: "", Command: "", Repeat: false}, false
	}

	return m.selected, true
}

func (m *Model) DeferredCommand() string {
	if m == nil || !m.hasSelected {
		return ""
	}

	return m.selected.Command
}

func (m *Model) LoadError() error {
	if m == nil {
		return nil
	}

	return m.err
}

func (m *Model) loadKeysCommand() tea.Cmd {
	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		if m.source == nil {
			return keyLoadMsg{
				bindings: nil,
				err:      oops.In("tui").Code("config_invalid").Wrap(errNilSource),
			}
		}

		ctx := m.lifecycle.operationContext()

		bindings, err := m.source.ListKeyBindings(ctx, m.queryTable)
		if err != nil && m.lifecycle.Err() == nil {
			zerolog.Ctx(ctx).Error().
				Str("component", "tui").
				Str("operation", "list_key_bindings").
				Str("status", "failed").
				Str("reason", "list_failed").
				Func(logging.Cause(err)).
				Msg("keys picker could not load tmux key bindings")
		}

		return keyLoadMsg{bindings: bindings, err: err}
	}
}

func (m *Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := keySpecFromMsg(msg)
	if isCloseKey(key) {
		return m, tea.Quit
	}

	if key == "enter" {
		return m.runSelected()
	}

	if key == "tab" {
		m.cycleTable(1)

		return m, nil
	}

	if key == "shift+tab" {
		m.cycleTable(-1)

		return m, nil
	}

	if m.handleMoveKey(key) {
		m.status = ""

		return m, nil
	}

	return m.updateInput(msg)
}

func (m *Model) handleMoveKey(key string) bool {
	switch key {
	case "up", "ctrl+p", "ctrl+k":
		m.move(-1)
	case "down", "ctrl+n", "ctrl+j":
		m.move(1)
	case "pgup":
		m.movePage(-m.listHeight())
	case "pgdown":
		m.movePage(m.listHeight())
	case "home":
		m.cursor = 0
		m.keepCursorVisible()
	case "end":
		if len(m.filtered) > 0 {
			m.cursor = len(m.filtered) - 1
			m.keepCursorVisible()
		}
	default:
		return false
	}

	return true
}

func (m *Model) updateInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	query := m.input.Value()

	var cmd tea.Cmd

	m.input, cmd = m.input.Update(msg)
	if m.input.Value() != query {
		m.status = ""
		m.filter()
	}

	return m, cmd
}

func (m *Model) handleWheel(mouse tea.Mouse) {
	switch mouse.Button {
	case tea.MouseWheelUp:
		m.movePage(-wheelStepDelta)
	case tea.MouseWheelDown:
		m.movePage(wheelStepDelta)
	case tea.MouseNone,
		tea.MouseLeft,
		tea.MouseMiddle,
		tea.MouseRight,
		tea.MouseWheelLeft,
		tea.MouseWheelRight,
		tea.MouseBackward,
		tea.MouseForward,
		tea.MouseButton10,
		tea.MouseButton11:
	}
}

func (m *Model) handleClick(mouse tea.Mouse) (tea.Model, tea.Cmd) {
	if mouse.Button != tea.MouseLeft {
		return m, nil
	}

	bodyWidth := m.chrome.BodyWidth(m.width)
	if mouse.X < frameLeftInset || mouse.X >= frameLeftInset+bodyWidth {
		return m, nil
	}

	if mouse.Y == tabBarRowY {
		m.selectTabAt(mouse.X)

		return m, nil
	}

	row := mouse.Y - listTopRowY
	index := m.listTop + row

	if row < 0 || row >= m.listHeight() || index < 0 || index >= len(m.filtered) {
		return m, nil
	}

	m.cursor = index
	m.keepCursorVisible()

	return m.runSelected()
}

func (m *Model) selectTabAt(x int) {
	// Frame left border + padding occupies two columns before body column 0.
	bodyX := x - frameLeftInset
	for _, span := range m.tabSpans() {
		if bodyX >= span.start && bodyX < span.end {
			m.setActiveTable(span.table)

			return
		}
	}
}

func (m *Model) cycleTable(delta int) {
	if len(m.tables) <= 1 {
		return
	}

	index := max(slices.Index(m.tables, m.activeTable), 0)

	next := (index + delta) % len(m.tables)
	if next < 0 {
		next += len(m.tables)
	}

	m.setActiveTable(m.tables[next])
}

func (m *Model) setActiveTable(table string) {
	if table == m.activeTable {
		return
	}

	m.activeTable = table
	m.status = ""
	m.cursor = 0
	m.listTop = 0
	m.filter()
}

func (m *Model) runSelected() (tea.Model, tea.Cmd) {
	if m.cursor < 0 || m.cursor >= len(m.filtered) {
		return m, nil
	}

	chosen := m.filtered[m.cursor]
	if !chosen.Runnable() {
		m.status = chosen.UnrunnableReason()

		return m, nil
	}

	m.selected = chosen
	m.hasSelected = true

	return m, tea.Quit
}

func (m *Model) move(delta int) {
	if len(m.filtered) == 0 {
		m.cursor = 0
		m.listTop = 0

		return
	}

	m.cursor = (m.cursor + delta) % len(m.filtered)
	if m.cursor < 0 {
		m.cursor += len(m.filtered)
	}

	m.keepCursorVisible()
}

func (m *Model) movePage(delta int) {
	if len(m.filtered) == 0 {
		m.cursor = 0
		m.listTop = 0

		return
	}

	m.cursor = min(max(m.cursor+delta, 0), len(m.filtered)-1)
	m.keepCursorVisible()
}

func (m *Model) keepCursorVisible() {
	height := m.listHeight()
	if m.cursor < m.listTop {
		m.listTop = m.cursor
	}

	if m.cursor >= m.listTop+height {
		m.listTop = m.cursor - height + 1
	}

	m.listTop = min(max(m.listTop, 0), max(len(m.filtered)-height, 0))
}

func (m *Model) listHeight() int {
	bodyHeight := m.chrome.BodyHeight(m.height)
	reserved := reservedRows

	if bodyHeight < compactMinBody {
		reserved = compactReserved
	}

	return max(bodyHeight-reserved, 1)
}

func (m *Model) showDetailRow() bool {
	return m.chrome.BodyHeight(m.height) >= compactMinBody
}

func (m *Model) rebuildTables() {
	seen := make(map[string]bool)
	found := make([]string, 0)

	for _, binding := range m.bindings {
		if binding.Table == "" || seen[binding.Table] {
			continue
		}

		seen[binding.Table] = true
		found = append(found, binding.Table)
	}

	slices.SortFunc(found, compareTables)

	switch len(found) {
	case 0:
		m.tables = []string{AllTables}
		m.activeTable = AllTables
	case 1:
		m.tables = found
		m.activeTable = found[0]
	default:
		m.tables = append([]string{AllTables}, found...)
		if !slices.Contains(m.tables, m.activeTable) {
			m.activeTable = AllTables
		}
	}
}

func (m *Model) filter() {
	query := strings.TrimSpace(m.input.Value())
	matched := m.matchQuery(query)

	counts := make(map[string]int, len(m.tables))
	counts[AllTables] = len(matched)

	filtered := make([]Binding, 0, len(matched))
	for _, binding := range matched {
		counts[binding.Table]++
		if m.activeTable == AllTables || binding.Table == m.activeTable {
			filtered = append(filtered, binding)
		}
	}

	m.tabCounts = counts
	m.filtered = filtered
	m.clampCursor()
	m.keepCursorVisible()
}

func (m *Model) matchQuery(query string) []Binding {
	if query == "" {
		return m.bindings
	}

	values := make([]string, len(m.bindings))
	for i, binding := range m.bindings {
		values[i] = binding.Table + " " + binding.Key + " " + binding.Description + " " + binding.Command
	}

	matches := fuzzy.Find(query, values)

	matched := make([]Binding, 0, len(matches))
	for _, match := range matches {
		matched = append(matched, m.bindings[match.Index])
	}

	return matched
}

func (m *Model) clampCursor() {
	if len(m.filtered) == 0 {
		m.cursor = 0
		m.listTop = 0

		return
	}

	if m.cursor >= len(m.filtered) {
		m.cursor = len(m.filtered) - 1
	}
}

func normalizeLoadedBindings(bindings []Binding, fallbackTable string) []Binding {
	fallback := normalizedQueryTable(fallbackTable)
	out := make([]Binding, len(bindings))

	for i, binding := range bindings {
		if binding.Table == "" {
			binding.Table = fallback
		}

		if binding.Description == "" {
			binding.Description = binding.Command
		}

		out[i] = binding
	}

	return out
}

func isCloseKey(key string) bool {
	return key == "esc" || key == "ctrl+c" || key == "ctrl+o"
}

func isCopyModeTable(table string) bool {
	return table == "copy-mode" || table == "copy-mode-vi"
}

func isMouseKey(key string) bool {
	for _, token := range []string{"Mouse", "Wheel", "DoubleClick", "TripleClick", "SecondClick"} {
		if strings.Contains(key, token) {
			return true
		}
	}

	return false
}

func keySpecFromMsg(msg tea.KeyPressMsg) string {
	if msg.Key().Mod != 0 {
		return msg.Keystroke()
	}

	return msg.String()
}
