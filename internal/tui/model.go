package tui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/rs/zerolog"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
	rowlayout "github.com/zigai/sesh/internal/display/layout"
	"github.com/zigai/sesh/internal/inbox"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/tui/providers"
	"github.com/zigai/sesh/internal/work"
)

const (
	modeFullscreen uiMode = iota
	modeInline
	modePopup
)

const (
	dialogNone dialogState = iota
	dialogConfirm
	dialogInputText
	dialogInputPath
)

const (
	statusNone statusLevel = iota
	statusError
	statusDegraded
)

const (
	degradedSourceAgents  = "agents"
	degradedSourceCatalog = "catalog"
	degradedSourceRemote  = "remote"
)

const (
	popupStartupContent popupStartupPresentation = iota
	popupStartupWaiting
	popupStartupLoading
)

const popupStartupWait = 150 * time.Millisecond

const remoteStatusTickInterval = 2 * time.Second

// ReplayKeyFloatingTerminal is the tmux key the invoking process replays on the popup's client
// after the picker closes, so the root binding for the floating terminal opens it.
const ReplayKeyFloatingTerminal = "C-p"

var (
	errNilConfig   = errors.New("config must not be nil")
	errNilState    = errors.New("state must not be nil")
	errModelClosed = errors.New("model is closed: state update rejected")
)

type (
	uiMode      int
	dialogState int
	statusLevel int
)

type popupStartupPresentation uint8

type popupStartupDeadlineMsg struct{}

type sessionActionResultMsg struct {
	operation      tuiLogOperation
	deferred       bool
	attach         bool
	err            error
	sessionName    string
	target         session.Session
	switchSession  string
	switchPane     string
	quit           bool
	refresh        bool
	statePersisted bool
	agentView      *agentViewStateUpdate
}

type agentViewStateUpdate struct {
	identity session.Identity
	paneID   string
}

type stateUpdateResultMsg struct {
	err error
}

type agentSummariesMsg struct {
	summaries   []session.AgentSummary
	snapshot    *AgentSnapshot
	revision    uint64
	polled      bool
	observation uint64
	err         error
}

type remoteCatalogMsg struct {
	catalog RemoteCatalog
	err     error
}

type (
	agentSummaryTickMsg struct{}
	agentClockTickMsg   struct{}
	remoteStatusTickMsg struct {
		now time.Time
	}
)

type Model struct {
	sessions             []session.Session
	displaySessions      []session.Session
	filtered             []session.Session
	listRows             []popupListRow
	selectableRows       []popupListRow
	focusedSession       string
	sessionPrefixPending bool
	tabMove              *tabMoveState
	movedAgentSelection  *sessionIdentity
	agentRelocations     []agentRelocation
	tabMoveObservation   uint64
	state                *session.State
	config               *config.Config
	sessionKeys          sessionKeyRules
	actionBindings       []action.Binding
	//exhaustruct:optional
	actionKeysCache    actionKeysCache
	cursor             int
	agentCursor        int
	listTop            int
	listViewportPolicy listViewportPolicy
	showHelp           bool
	width              int
	height             int
	terminal           *os.File
	//exhaustruct:optional
	execRunner                   func(*exec.Cmd, func(error) tea.Msg) tea.Cmd
	mode                         uiMode
	displayMode                  displayMode
	initialAgentSelectionPending bool
	displayModes                 []displayMode
	agentSort                    agentSort
	sessionFormats               sessionRowFormats
	textInput                    textinput.Model
	textParamInput               textinput.Model
	pathInput                    textinput.Model
	dialog                       dialogState
	pending                      *pendingAction
	confirmYes                   bool
	pathSuggestions              []string
	pathSuggestionIndex          int
	pathSuggestionTop            int
	pathState                    pathState
	deletingSessions             []session.Session
	markedAgents                 map[agentMarkKey]bool
	statusMessage                string
	statusLevel                  statusLevel
	degradedSources              map[string]string
	footerHoverDesc              string
	statusBadgeHovered           bool
	sessionLoadErr               error
	agentSummaryErr              error
	remoteCatalogErr             error
	remoteCatalog                RemoteCatalog
	originRows                   []session.Session
	originObservation            uint64
	originLoadErr                error
	remoteCatalogWatchDelivered  bool
	remoteCatalogObservation     uint64
	switchAfterQuit              string
	replayKey                    string
	taskProject                  string
	paneAfterQuit                string
	loadingSessions              bool
	popupStartup                 popupStartupPresentation
	deferFirstFrameLog           bool
	pendingFirstFrame            *pendingFirstFrame
	launchedAt                   time.Time
	initializedAt                time.Time
	agentLayoutKey               agentLayoutReflow
	agentRowRatchet              rowlayout.RatchetState
	providerRunner               providers.Runner
	resourceSample               providers.ResourceSample
	resourceEpisode              logging.Episode
	resourceProcRoot             string
	ghEntries                    map[ghKey]ghEntry
	ghEpisode                    logging.Episode
	customFields                 customFieldState
	agentGit                     map[string]agentGitCacheEntry
	agentGitEpisode              logging.Episode
	episodes                     tuiEpisodes
	gitScan                      gitScanner
	gitCache                     *GitMetadataCache
	remoteCatalogUpdates         chan remoteCatalogMsg
	remoteCatalogWatchStarted    bool
	agentSummaryUpdates          chan agentSummariesMsg
	agentSummaryWatchStarted     bool
	agentSummaryRevision         uint64
	agentSummaryObservation      uint64
	agentSummaries               []session.AgentSummary
	tasks                        []task.Live
	tasksErr                     error
	work                         []work.Item
	workSynced                   bool
	pendingResume                *remoteResume
	closedExpanded               map[string]bool
	openedSections               map[string]bool
	fittingHeights               fittingHeights
	inboxItems                   map[string]inboxItem
	inboxGroupKeys               map[string]string
	menu                         *rowMenu
	inbox                        inbox.State
	inboxErr                     error
	inboxDataPending             bool
	inboxRevision                uint64
	sessionLoadGeneration        uint64
	evidence                     map[string]evidenceEntry
	evidenceLoading              bool
	inboxGroup                   string
	carriedSelection             sessionIdentity
	tasksSynced                  bool
	taskRunTickPending           bool
	deferredSwitch               session.Session
	hasDeferredSwitch            bool
	deferredAttach               session.Session
	hasDeferredAttach            bool
	deferredRemoteAttach         session.Session
	hasDeferredRemoteAttach      bool
	remoteAttachPane             string
	originDetachAfterQuit        bool
	lifecycle                    *lifecycle
	logger                       zerolog.Logger
	deps                         Services
}

func NewPopupModel(
	ctx context.Context,
	cfg *config.Config,
	st *session.State,
	services Services,
) (*Model, error) {
	model, err := buildModel(ctx, cfg, st, services)
	if err != nil {
		return nil, err
	}

	model.mode = modePopup

	return model, nil
}

func NewModel(
	ctx context.Context,
	cfg *config.Config,
	st *session.State,
	services Services,
) (*Model, error) {
	return buildModel(ctx, cfg, st, services)
}

func NewInlineModel(
	ctx context.Context,
	cfg *config.Config,
	st *session.State,
	services Services,
) (*Model, error) {
	model, err := buildModel(ctx, cfg, st, services)
	if err != nil {
		return nil, err
	}

	model.mode = modeInline

	return model, nil
}

func NewFullscreenModel(
	ctx context.Context,
	cfg *config.Config,
	st *session.State,
	services Services,
) (*Model, error) {
	model, err := buildModel(ctx, cfg, st, services)
	if err != nil {
		return nil, err
	}

	model.mode = modeFullscreen

	return model, nil
}

func detectUIMode(deps Services) uiMode {
	if deps.Detector == nil || !deps.Detector.TmuxIsInsideTmux() {
		return modeFullscreen
	}

	if os.Getenv("TMUX_POPUP") != "" {
		return modePopup
	}

	return modeInline
}

func buildModel(
	ctx context.Context,
	cfg *config.Config,
	st *session.State,
	deps Services,
) (*Model, error) {
	if cfg == nil {
		return nil, errNilConfig
	}

	if st == nil {
		return nil, errNilState
	}

	if err := validateServices(deps); err != nil {
		return nil, err
	}

	textInputStyles := newTextInputStyles(cfg)
	textInput := newTextInput(textInputStyles)
	textInput.Focus()

	pathInput := newTextInput(textInputStyles)
	textParamInput := newTextInput(textInputStyles)

	displayModes := configuredDisplayModes(cfg)
	displayMode := initialDisplayMode(st.PopupDisplayMode, displayModes)

	formats, err := compileSessionRowFormats(cfg.Display, cfg.Settings)
	if err != nil {
		return nil, err
	}

	customFields, err := newCustomFieldState(formats, cfg.Display.Fields)
	if err != nil {
		return nil, err
	}

	bindings, err := action.Bindings(cfg)
	if err != nil {
		return nil, fmt.Errorf("resolve picker key bindings: %w", err)
	}

	return &Model{
		sessions:                     []session.Session{},
		displaySessions:              []session.Session{},
		filtered:                     []session.Session{},
		listRows:                     []popupListRow{},
		selectableRows:               []popupListRow{},
		focusedSession:               "",
		sessionPrefixPending:         false,
		tabMove:                      nil,
		movedAgentSelection:          nil,
		agentRelocations:             nil,
		markedAgents:                 nil,
		tabMoveObservation:           0,
		state:                        st,
		config:                       cfg,
		sessionKeys:                  newSessionKeyRules(cfg, bindings),
		actionBindings:               bindings,
		cursor:                       0,
		agentCursor:                  parentAgentIndex,
		listTop:                      0,
		listViewportPolicy:           listViewportFollowSelection,
		showHelp:                     false,
		width:                        0,
		height:                       0,
		terminal:                     nil,
		mode:                         detectUIMode(deps),
		displayMode:                  displayMode,
		initialAgentSelectionPending: displayMode == displayModeAgents,
		displayModes:                 displayModes,
		agentSort:                    parseAgentSort(cfg.AgentSessions.PopupSort),
		sessionFormats:               formats,
		textInput:                    textInput,
		textParamInput:               textParamInput,
		pathInput:                    pathInput,
		dialog:                       dialogNone,
		pending:                      nil,
		confirmYes:                   false,
		pathSuggestions:              nil,
		pathSuggestionIndex:          0,
		pathSuggestionTop:            0,
		pathState:                    pathUnknown,
		deletingSessions:             nil,
		statusMessage:                "",
		statusLevel:                  statusNone,
		degradedSources:              nil,
		footerHoverDesc:              "",
		statusBadgeHovered:           false,
		sessionLoadErr:               nil,
		agentSummaryErr:              nil,
		remoteCatalogErr:             nil,
		remoteCatalog:                RemoteCatalog{GeneratedAt: time.Time{}, Connections: nil},
		originRows:                   nil,
		originObservation:            0,
		originLoadErr:                nil,
		remoteCatalogWatchDelivered:  false,
		remoteCatalogObservation:     0,
		switchAfterQuit:              "",
		paneAfterQuit:                "",
		replayKey:                    "",
		taskProject:                  "",
		loadingSessions:              false,
		popupStartup:                 popupStartupContent,
		deferFirstFrameLog:           false,
		pendingFirstFrame:            nil,
		launchedAt:                   time.Time{},
		initializedAt:                time.Time{},
		agentLayoutKey: agentLayoutReflow{
			width:       0,
			displayMode: "",
			uiMode:      modeFullscreen,
			query:       "",
		},
		agentRowRatchet:  rowlayout.RatchetState{},
		providerRunner:   providers.Runner{},
		resourceSample:   providers.ResourceSample{At: time.Time{}, Processes: nil},
		resourceEpisode:  logging.Episode{},
		resourceProcRoot: "",
		ghEntries:        nil,
		ghEpisode:        logging.Episode{},
		customFields:     customFields,
		agentGit:         map[string]agentGitCacheEntry{},
		agentGitEpisode:  logging.Episode{},
		episodes: tuiEpisodes{
			catalog:         logging.Episode{},
			origin:          logging.Episode{},
			remoteCatalog:   logging.Episode{},
			agentSummaries:  logging.Episode{},
			tasks:           logging.Episode{},
			work:            logging.Episode{},
			inbox:           logging.Episode{},
			syncTasks:       logging.Episode{},
			syncWork:        logging.Episode{},
			paneLocations:   logging.Episode{},
			pathSuggestions: logging.Episode{},
			resourceCache:   logging.Episode{},
			agentGitCache:   logging.Episode{},
		},
		gitScan:                   scanGitMetadata,
		gitCache:                  nil,
		remoteCatalogUpdates:      make(chan remoteCatalogMsg, 1),
		remoteCatalogWatchStarted: false,
		agentSummaryUpdates:       make(chan agentSummariesMsg, 1),
		agentSummaryWatchStarted:  false,
		agentSummaryRevision:      0,
		agentSummaryObservation:   0,
		agentSummaries:            nil,
		tasks:                     nil,
		tasksErr:                  nil,
		work:                      nil,
		workSynced:                false,
		pendingResume:             nil,
		closedExpanded:            map[string]bool{},
		openedSections:            map[string]bool{},
		fittingHeights:            make(fittingHeights),
		inboxItems:                map[string]inboxItem{},
		inboxGroupKeys:            map[string]string{},
		menu:                      nil,
		inbox:                     inbox.State{Version: 0, Snoozes: nil, Unseen: nil},
		inboxErr:                  nil,
		inboxDataPending:          false,
		inboxRevision:             0,
		sessionLoadGeneration:     0,
		evidence:                  map[string]evidenceEntry{},
		evidenceLoading:           false,
		inboxGroup:                cfg.Inbox.Group,
		carriedSelection:          emptySessionIdentity(),
		tasksSynced:               false,
		taskRunTickPending:        false,
		deferredSwitch:            emptySession(),
		hasDeferredSwitch:         false,
		deferredAttach:            emptySession(),
		hasDeferredAttach:         false,
		deferredRemoteAttach:      emptySession(),
		hasDeferredRemoteAttach:   false,
		remoteAttachPane:          "",
		originDetachAfterQuit:     false,
		lifecycle:                 newLifecycle(ctx),
		logger:                    *zerolog.Ctx(ctx),
		deps:                      deps,
	}, nil
}

func newTextInput(styles textinput.Styles) textinput.Model {
	input := textinput.New()
	input.Placeholder = ""
	input.Prompt = ""
	input.CharLimit = 256
	input.SetStyles(styles)

	return input
}

func newTextInputStyles(cfg *config.Config) textinput.Styles {
	styles := textinput.DefaultDarkStyles()
	styles.Focused.Text = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	styles.Blurred.Text = styles.Focused.Text
	styles.Focused.Placeholder = lipgloss.NewStyle().Foreground(lipgloss.Color(cfg.Theme.Muted))
	styles.Blurred.Placeholder = styles.Focused.Placeholder
	styles.Cursor.Color = lipgloss.Color("15")
	styles.Cursor.Shape = tea.CursorBlock
	styles.Cursor.Blink = true

	return styles
}

func (m *Model) Close(ctx context.Context) {
	if m == nil {
		return
	}

	ctx, cancel := m.customFieldCacheContext(ctx)
	defer cancel()

	m.flushCustomFieldCaches(ctx)
	m.providerRunner.Close()

	if !m.lifecycle.Close() {
		m.logger.Warn().
			Str("component", "tui").
			Str("operation", "tui_shutdown_drain").
			Str("status", "degraded").
			Str("reason", "drain_timeout").
			Msg("tui workers did not finish before shutdown")
	}
}

func (m *Model) SetTerminal(terminal *os.File) {
	m.terminal = terminal
}

func (m *Model) SetExecRunner(runner func(*exec.Cmd, func(error) tea.Msg) tea.Cmd) {
	m.execRunner = runner
}

func (m *Model) SetSize(width int, height int) {
	if m == nil || width <= 0 || height <= 0 {
		return
	}

	m.width = width
	m.height = height
}

func (m *Model) SetInitialSessions(sessions []session.Session) {
	if m == nil || len(sessions) == 0 {
		return
	}

	m.applySessionRows(sessionLoadResultMsg{
		sessions:          sessions,
		originQueried:     false,
		originErr:         nil,
		status:            session.StatusComplete,
		catalogErr:        nil,
		agentSummaryErr:   nil,
		agentSummaries:    nil,
		agentObservation:  0,
		moveObservation:   0,
		tasks:             nil,
		tasksLoaded:       false,
		tasksErr:          nil,
		work:              nil,
		workLoaded:        false,
		workErr:           nil,
		inbox:             inbox.State{Version: 0, Snoozes: nil, Unseen: nil},
		inboxLoaded:       false,
		inboxErr:          nil,
		inboxRevision:     0,
		loadGeneration:    0,
		agentGit:          m.agentGit,
		customFieldCache:  nil,
		remoteCatalog:     RemoteCatalog{GeneratedAt: time.Time{}, Connections: nil},
		remoteErr:         nil,
		remoteObservation: 0,
		timing: sessionLoadTiming{
			catalog:    0,
			agents:     0,
			agentParts: AgentLoadTiming{List: 0, Names: 0, Titles: 0, Panes: 0},
		},
	})
	m.loadingSessions = false
	m.popupStartup = popupStartupContent
}

func (m *Model) SetLaunchedAt(launchedAt time.Time) {
	if m != nil {
		m.launchedAt = launchedAt
	}
}

func (m *Model) SetDeferFirstFrameLog(deferLog bool) {
	if m != nil {
		m.deferFirstFrameLog = deferLog
	}
}

func (m *Model) RecordFirstFramePainted(paintedAt time.Time) {
	if m == nil || m.pendingFirstFrame == nil {
		return
	}

	pending := m.pendingFirstFrame
	m.pendingFirstFrame = nil

	if pending.rowsShown {
		apply, renderWrite, hasRender := paintedRenderDurations(pending, paintedAt)
		logTUIRowsShown(
			m.operationContext(),
			paintedAt.Sub(m.initializedAt),
			apply,
			renderWrite,
			hasRender,
			pending.loaders,
		)

		return
	}

	logTUIFirstFrame(
		m.operationContext(),
		paintedFirstFrameTiming(m.initializedAt, m.launchedAt, pending, paintedAt),
	)
}

func (m *Model) DeferredSwitchTarget() (session.Session, bool) {
	return m.deferredSwitch, m.hasDeferredSwitch
}

func (m *Model) DeferredSwitchSession() string {
	if m.hasDeferredSwitch {
		return m.deferredSwitch.Name
	}

	return m.switchAfterQuit
}

func (m *Model) DeferredAttachTarget() (session.Session, bool) {
	return m.deferredAttach, m.hasDeferredAttach
}

func (m *Model) DeferredAttachSession() string {
	if m.hasDeferredAttach {
		return m.deferredAttach.Name
	}

	return ""
}

func (m *Model) ReplayKey() string {
	return m.replayKey
}

// FittingPopupHeights returns the auto-growth height for each display mode shown.
// Agents mode counts only session headings and rows for sessions with agents.
func (m *Model) FittingPopupHeights() []session.PopupHeight {
	heights := make([]session.PopupHeight, 0, len(m.fittingHeights))
	for mode, height := range m.fittingHeights {
		heights = append(heights, session.PopupHeight{Mode: string(mode), Height: height})
	}

	return heights
}

func (m *Model) TaskProject() string {
	return m.taskProject
}

func (m *Model) DeferredSwitchPane() string {
	return m.paneAfterQuit
}

func (m *Model) DeferredRemoteAttach() (session.Session, string, bool) {
	return m.deferredRemoteAttach, m.remoteAttachPane, m.hasDeferredRemoteAttach
}

func (m *Model) DeferredOriginDetach() bool {
	return m.originDetachAfterQuit
}

func (m *Model) Init() tea.Cmd {
	m.initializedAt = time.Now()

	if len(m.sessions) == 0 {
		m.loadingSessions = true
		if m.mode == modePopup {
			m.popupStartup = popupStartupWaiting
		}
	}

	commands := []tea.Cmd{
		m.textInput.Focus(),
		textinput.Blink,
		m.loadInitialSessionsCommand(),
		m.loadOriginSessionsCommand(),
		m.agentPositionTickCommand(),
	}

	if m.popupStartup == popupStartupWaiting {
		commands = append(commands, tea.Tick(popupStartupWait, func(time.Time) tea.Msg {
			return popupStartupDeadlineMsg{}
		}))
	}

	if remoteSessionsEnabled(m.config, m.deps) {
		commands = append(commands, m.remoteStatusTickCommand())
	}

	if command := m.startRemoteCatalogWatchCommand(); command != nil {
		commands = append(commands, command, m.waitRemoteCatalogUpdateCommand())
	}

	if !m.loadingSessions {
		if command := m.startAgentSummaryWatchCommand(); command != nil {
			commands = append(commands, command)
		}

		if m.agentSummaryWatchStarted {
			commands = append(commands, m.waitAgentSummaryUpdateCommand())
		}
	}

	if m.config.AgentSessions.Enabled && m.config.AgentSessions.PopupCounts {
		commands = append(commands, m.agentSummaryTickCommand())
	}

	commands = append(commands, m.agentClockTickCommand(), m.agentGitTickCommand())

	return tea.Batch(commands...)
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.lifecycle.Closed() {
		return m, nil
	}

	model, command := m.update(msg)
	if sync := m.syncCustomFields(); sync != nil {
		command = tea.Batch(command, sync)
	}

	return model, command
}

func (m *Model) View() tea.View {
	content := "\n"
	if m.popupStartup != popupStartupWaiting {
		content = m.viewContent()
	}

	view := tea.NewView(content)

	view.AltScreen = m.mode != modeInline
	if m.mode != modeInline {
		view.MouseMode = tea.MouseModeAllMotion
	}

	return view
}

func (m *Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if handler := m.handleModelMessage(msg); handler != nil {
		return handler()
	}

	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		return m.handleKeyPressMsg(msg)
	case tea.MouseClickMsg:
		return m.handleMouseClickMsg(msg)
	case tea.MouseWheelMsg:
		return m.handleMouseWheelMsg(msg)
	case tea.MouseMotionMsg:
		return m.handleMouseMotionMsg(msg)
	default:
		return m.updateTextInput(msg)
	}
}

func (m *Model) operationContext() context.Context {
	return m.logger.WithContext(m.lifecycle)
}

func (m *Model) setErrorStatus(message string) {
	m.statusMessage = message
	m.statusLevel = statusError
}

func (m *Model) saveState(ctx context.Context, update session.StateUpdate) error {
	if m.lifecycle.Closed() || ctx.Err() != nil {
		return errModelClosed
	}

	if err := m.deps.State.UpdateModelState(ctx, update); err != nil {
		return oops.In("tui").With("operation", "save_state").Wrap(err)
	}

	return nil
}

func (m *Model) updateState(ctx context.Context, update session.StateUpdate) error {
	if err := m.saveState(ctx, update); err != nil {
		return err
	}

	// m.state belongs to the update loop, so commands call saveState instead.
	if m.state != nil {
		update(m.state)
	}

	return nil
}

func (m *Model) handleKeyPressMsg(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Once the user navigates again, a late agent refresh must not steal selection.
	m.movedAgentSelection = nil

	if m.popupStartup != popupStartupContent {
		if cmd := m.handleNavigationKeys(msg); cmd != nil {
			return cmd()
		}

		return m.handleSearchInput(msg)()
	}

	if cmd := m.handleDialogKeys(msg); cmd != nil {
		return cmd()
	}

	if cmd := m.handleMenuKeys(msg); cmd != nil {
		return cmd()
	}

	if m.showHelp {
		m.showHelp = false

		return m, nil
	}

	if m.tabMove != nil {
		return m.handleTabMoveKeys(msg)
	}

	if cmd := m.handleSessionPrefixKeys(msg); cmd != nil {
		return cmd()
	}

	if cmd := m.handleSessionFocusKeys(msg); cmd != nil {
		return cmd()
	}

	if cmd := m.handleNavigationKeys(msg); cmd != nil {
		return cmd()
	}

	if cmd := m.handleActionKeys(msg); cmd != nil {
		return cmd()
	}

	if cmd := m.handleSearchInput(msg); cmd != nil {
		return cmd()
	}

	return m, nil
}

func (m *Model) handleMouseClickMsg(msg tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	m.movedAgentSelection = nil

	if cmd := m.handleMouseClick(msg.Mouse()); cmd != nil {
		return cmd()
	}

	return m, nil
}

func (m *Model) handleMouseWheelMsg(msg tea.MouseWheelMsg) (tea.Model, tea.Cmd) {
	m.movedAgentSelection = nil

	if cmd := m.handleMouseWheel(msg.Mouse()); cmd != nil {
		return cmd()
	}

	return m, nil
}

func (m *Model) handleMouseMotionMsg(msg tea.MouseMotionMsg) (tea.Model, tea.Cmd) {
	if cmd := m.handleMouseMotion(msg.Mouse()); cmd != nil {
		return cmd()
	}

	return m, nil
}

func (m *Model) updateTextInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.tabMove != nil && m.tabMove.pending {
		return m, nil
	}

	switch m.dialog {
	case dialogInputText:
		return m.handleTextDialogInput(msg)()
	case dialogInputPath:
		return m.handlePathDialogInput(msg)()
	case dialogNone:
		return m.handleSearchInput(msg)()
	case dialogConfirm:
		return m, nil
	}

	return m, nil
}

func (m *Model) handleTickModelMessage(msg tea.Msg) func() (tea.Model, tea.Cmd) {
	if handler := m.handleProviderModelMessage(msg); handler != nil {
		return handler
	}

	switch msg := msg.(type) {
	case popupStartupDeadlineMsg:
		return m.handlePopupStartupDeadline
	case agentSummaryTickMsg:
		return func() (tea.Model, tea.Cmd) {
			return m, tea.Batch(m.loadAgentSummariesCommand(), m.agentSummaryTickCommand())
		}
	case agentPositionTickMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.loadAgentPositionsCommand()

			return m, cmd
		}
	case agentPositionsMsg:
		return func() (tea.Model, tea.Cmd) {
			m.applyAgentPositions(msg)
			cmd := m.agentPositionTickCommand()

			return m, cmd
		}
	case agentClockTickMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.agentClockTickCommand()

			return m, cmd
		}
	case remoteStatusTickMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleRemoteStatusTick(msg.now)
			cmd := m.remoteStatusTickCommand()

			return m, cmd
		}
	default:
		return nil
	}
}

func (m *Model) handleProviderModelMessage(msg tea.Msg) func() (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case agentGitTickMsg:
		return func() (tea.Model, tea.Cmd) {
			m.providerRunner.TickFired(providers.Git)

			return m, tea.Batch(m.loadAgentGitCommand(), m.loadEvidenceCommand())
		}
	case agentGitResultMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.handleAgentGit(msg)

			return m, cmd
		}
	case resourceTickMsg:
		return func() (tea.Model, tea.Cmd) {
			m.providerRunner.TickFired(providers.Resource)
			cmd := m.loadResourceCommand()

			return m, cmd
		}
	case resourceResultMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.handleResource(msg)

			return m, cmd
		}
	case ghTickMsg:
		return func() (tea.Model, tea.Cmd) {
			m.providerRunner.TickFired(providers.GH)
			cmd := m.loadGHCommand()

			return m, cmd
		}
	case ghResultMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.handleGH(msg)

			return m, cmd
		}
	case customFieldResultMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleCustomFieldResult(msg)

			return m, nil
		}
	case customFieldTickMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.handleCustomFieldTick(msg)

			return m, cmd
		}
	default:
		return nil
	}
}

func (m *Model) handleModelMessage(msg tea.Msg) func() (tea.Model, tea.Cmd) {
	if tickHandler := m.handleTickModelMessage(msg); tickHandler != nil {
		return tickHandler
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleWindowSize(msg)

			return m, nil
		}

	case refreshMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleRefresh()

			return m, nil
		}

	case sessionLoadResultMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.handleSessionLoadResult(msg)

			return m, cmd
		}
	case taskSyncMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.handleTaskSync(msg)

			return m, cmd
		}
	case workSyncMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.handleWorkSync(msg)

			return m, cmd
		}
	case taskRunTickMsg:
		return func() (tea.Model, tea.Cmd) {
			m.taskRunTickPending = false

			cmd := m.refreshSessions()

			return m, cmd
		}
	case originSessionsMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleOriginSessions(msg)

			return m, nil
		}

	case agentSummariesMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.handleAgentSummaries(msg)

			if !m.agentSummaryWatchStarted {
				return m, cmd
			}

			return m, tea.Batch(cmd, m.waitAgentSummaryUpdateCommand())
		}

	case remoteCatalogMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleRemoteCatalog(msg)

			return m, tea.Batch(
				m.waitRemoteCatalogUpdateCommand(),
				m.attachPendingResumeWhenListed(),
			)
		}
	}

	return m.handleResultMessage(msg)
}

func (m *Model) handleResultMessage(msg tea.Msg) func() (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case sessionActionResultMsg:
		return func() (tea.Model, tea.Cmd) {
			return m.handleSessionActionResult(msg)
		}
	case actionResultMsg:
		return func() (tea.Model, tea.Cmd) {
			return m.handleActionResult(msg)
		}
	case batchActionResultMsg:
		return func() (tea.Model, tea.Cmd) {
			return m.handleBatchActionResult(msg)
		}
	case sessionKeysSavedMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleSessionKeysSaved(msg)

			return m, nil
		}
	case inboxUpdatedMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleInboxUpdated(msg)

			return m, nil
		}
	case inboxDataLoadedMsg:
		return func() (tea.Model, tea.Cmd) {
			cmd := m.handleInboxDataLoaded(msg)

			return m, cmd
		}
	case evidenceResultMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleEvidence(msg)

			return m, nil
		}
	case openedMsg:
		return func() (tea.Model, tea.Cmd) {
			m.handleOpened(msg)

			return m, nil
		}
	case stateUpdateResultMsg:
		return func() (tea.Model, tea.Cmd) {
			if msg.err != nil {
				logTUIFailure(m.operationContext(), tuiOperationSaveState, msg.err)
				m.setErrorStatusf("Failed to save state: %v", msg.err)
			}

			return m, nil
		}
	default:
		return nil
	}
}

func (m *Model) handleWindowSize(msg tea.WindowSizeMsg) {
	if msg.Height > m.height && m.listViewportPolicy == listViewportFollowSelection {
		m.listTop = max(m.listTop-(msg.Height-m.height), 0)
	}

	m.width = msg.Width
	m.height = msg.Height
}

func (m *Model) handlePopupStartupDeadline() (tea.Model, tea.Cmd) {
	if m.popupStartup == popupStartupWaiting {
		now := time.Now()
		if m.deferFirstFrameLog {
			m.pendingFirstFrame = &pendingFirstFrame{
				readyAt:   now,
				appliedAt: now,
				loaders:   nil,
				rowsShown: false,
			}
		} else {
			logTUIFirstFrame(
				m.operationContext(),
				firstFrameTimingAt(m.initializedAt, m.launchedAt, nil, now),
			)
		}

		m.popupStartup = popupStartupLoading
	}

	return m, nil
}

func (m *Model) setDegradedSource(source string, message string) {
	if m.degradedSources == nil {
		m.degradedSources = map[string]string{}
	}

	m.degradedSources[source] = message
	m.applyDegradedStatus()
}

func (m *Model) clearDegradedSource(source string) {
	if m.degradedSources == nil {
		return
	}

	delete(m.degradedSources, source)
	m.applyDegradedStatus()
}

func (m *Model) applyDegradedStatus() {
	if m.statusLevel == statusError {
		return
	}

	if len(m.degradedSources) == 0 {
		if m.statusLevel == statusDegraded {
			m.statusMessage = ""
			m.statusLevel = statusNone
		}

		return
	}

	sources := slices.Sorted(maps.Keys(m.degradedSources))
	parts := make([]string, 0, len(sources))

	for _, source := range sources {
		parts = append(parts, m.degradedSources[source])
	}

	m.statusMessage = strings.Join(parts, "; ")
	m.statusLevel = statusDegraded
}

func (m *Model) hasStatusBadge() bool {
	return m.statusLevel != statusNone && m.statusMessage != ""
}

func emptySession() session.Session {
	var s session.Session

	return s
}

func (m *Model) sessionIdentityForName(sessionName string) session.Identity {
	var fallback session.Identity

	for _, row := range m.sessions {
		if row.Name != sessionName {
			continue
		}

		if row.Kind == session.KindLive {
			return row.SemanticIdentity()
		}

		if fallback.Name == "" {
			fallback = row.SemanticIdentity()
		}
	}

	if fallback.Name != "" {
		return fallback
	}

	return session.Identity{
		Origin:           "",
		ConnectionID:     "",
		Socket:           "",
		RepositorySource: "",
		Name:             sessionName,
	}
}
