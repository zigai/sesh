package tui

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/display"
	"github.com/zigai/sesh/internal/fields"
	"github.com/zigai/sesh/internal/inbox"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/tui/providers"
	"github.com/zigai/sesh/internal/work"
)

const (
	originDiscoveryTimeout        = 200 * time.Millisecond
	originInitialDiscoveryTimeout = 5 * time.Second
)

type originSessionsMsg struct {
	rows        []session.Session
	observation uint64
	err         error
}

type sessionLoadResultMsg struct {
	sessions          []session.Session
	originQueried     bool
	originErr         error
	status            session.CatalogStatus
	catalogErr        error
	agentSummaryErr   error
	agentSummaries    []session.AgentSummary
	agentObservation  uint64
	moveObservation   uint64
	tasks             []task.Live
	tasksLoaded       bool
	tasksErr          error
	work              []work.Item
	workLoaded        bool
	workErr           error
	inbox             inbox.State
	inboxLoaded       bool
	inboxErr          error
	inboxRevision     uint64
	loadGeneration    uint64
	agentGit          map[string]agentGitCacheEntry
	customFieldCache  map[string]map[string]fields.CacheEntry
	remoteCatalog     RemoteCatalog
	remoteErr         error
	remoteObservation uint64
	timing            sessionLoadTiming
}

type sessionLoadTiming struct {
	catalog    time.Duration
	agents     time.Duration
	agentParts AgentLoadTiming
}

type inboxDataLoadedMsg struct {
	tasks          []task.Live
	tasksLoaded    bool
	tasksErr       error
	work           []work.Item
	workLoaded     bool
	workErr        error
	inbox          inbox.State
	inboxLoaded    bool
	inboxErr       error
	inboxRevision  uint64
	loadGeneration uint64
}

type refreshMsg struct{}

func (m *Model) loadSessions() error {
	m.sessionLoadGeneration++
	result := loadSessionRows(m.operationContext(), m.config, m.deps, m.agentRelocations...)
	result.remoteObservation = m.remoteCatalogObservation
	result.agentObservation = m.agentSummaryObservation
	result.moveObservation = m.tabMoveObservation
	result.inboxRevision = m.inboxRevision
	result.loadGeneration = m.sessionLoadGeneration

	if result.catalogErr != nil && len(result.sessions) == 0 {
		m.observeCatalogLoad(result.catalogErr, tuiLogOutcomeFailure)

		return result.catalogErr
	}

	m.observeCatalogLoad(result.catalogErr, tuiLogOutcomeDegradation)
	m.applySessionRows(result)

	return nil
}

func loadSessionRows(
	ctx context.Context,
	cfg *config.Config,
	deps Services,
	moves ...agentRelocation,
) sessionLoadResultMsg {
	return loadSessionRowsWithOptions(ctx, cfg, deps, inboxModeEnabled(cfg), moves...)
}

func loadSessionRowsWithOptions(
	ctx context.Context,
	cfg *config.Config,
	deps Services,
	includeInbox bool,
	moves ...agentRelocation,
) sessionLoadResultMsg {
	var (
		catalogResult   session.CatalogResult
		catalogErr      error
		agentSummaries  []session.AgentSummary
		agentSummaryErr error
		remoteCatalog   RemoteCatalog
		remoteErr       error
		originRows      []session.Session
		originErr       error
		tasks           []task.Live
		tasksErr        error
		workItems       []work.Item
		workErr         error
		inboxState      inbox.State
		inboxErr        error
	)

	tasksLoaded := includeInbox && deps.Tasks != nil
	inboxLoaded := includeInbox && deps.Inbox != nil
	workLoaded := includeInbox && deps.Work != nil

	var (
		loaders sync.WaitGroup
		timing  sessionLoadTiming
	)

	loaders.Go(func() {
		started := time.Now()
		catalogResult, catalogErr = deps.Catalog.LoadCatalog(ctx)
		timing.catalog = time.Since(started)
	})

	loaders.Go(func() {
		started := time.Now()
		agentSummaries, timing.agentParts, agentSummaryErr = loadAgentSummaries(
			ctx,
			cfg,
			deps,
			moves...,
		)
		timing.agents = time.Since(started)
	})

	if tasksLoaded {
		loaders.Go(func() {
			tasks, tasksErr = deps.Tasks.LoadTasks(ctx)
		})
	}

	if workLoaded {
		loaders.Go(func() {
			workItems, workErr = deps.Work.LoadWork(ctx)
		})
	}

	if inboxLoaded {
		loaders.Go(func() {
			inboxState, inboxErr = deps.Inbox.LoadInbox(ctx)
		})
	}

	if remoteSessionsEnabled(cfg, deps) {
		loaders.Go(func() {
			remoteCatalog, remoteErr = deps.Remote.LoadRemoteCatalog()
		})
	}

	if deps.OriginBridge != nil {
		loaders.Go(func() {
			bridgeCtx, cancel := context.WithTimeout(ctx, originDiscoveryTimeout)
			defer cancel()

			_, originRows, originErr = deps.OriginBridge.LoadOriginSessions(bridgeCtx)
		})
	}

	loaders.Wait()

	if catalogErr != nil && len(catalogResult.Sessions) == 0 {
		return sessionLoadResultMsg{
			sessions:          nil,
			originQueried:     deps.OriginBridge != nil,
			originErr:         originErr,
			status:            catalogResult.Status,
			catalogErr:        catalogErr,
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
			agentGit:          nil,
			customFieldCache:  nil,
			remoteCatalog:     RemoteCatalog{GeneratedAt: time.Time{}, Connections: nil},
			remoteErr:         nil,
			remoteObservation: 0,
			timing:            timing,
		}
	}

	if agentSummaryErr != nil {
		agentSummaries = nil
	}

	localRows := applyAgentSummaries(catalogResult.Sessions, agentSummaries)
	localRows = append(localRows, originRows...)

	return sessionLoadResultMsg{
		sessions:          mergeRemoteSessionRows(localRows, remoteCatalog, cfg, nil, time.Now()),
		originQueried:     deps.OriginBridge != nil,
		originErr:         originErr,
		status:            catalogResult.Status,
		catalogErr:        catalogErr,
		agentSummaryErr:   agentSummaryErr,
		agentSummaries:    agentSummaries,
		agentObservation:  0,
		moveObservation:   0,
		tasks:             tasks,
		tasksLoaded:       tasksLoaded,
		tasksErr:          tasksErr,
		work:              workItems,
		workLoaded:        workLoaded,
		workErr:           workErr,
		inbox:             inboxState,
		inboxLoaded:       inboxLoaded,
		inboxErr:          inboxErr,
		inboxRevision:     0,
		loadGeneration:    0,
		agentGit:          nil,
		customFieldCache:  nil,
		remoteCatalog:     remoteCatalog,
		remoteErr:         remoteErr,
		remoteObservation: 0,
		timing:            timing,
	}
}

func loadInitialSessionRows(
	ctx context.Context,
	cfg *config.Config,
	deps Services,
	includeInbox bool,
) sessionLoadResultMsg {
	deps.OriginBridge = nil

	return loadSessionRowsWithOptions(ctx, cfg, deps, includeInbox)
}

func applyAgentSummaries(
	rows []session.Session,
	summaries []session.AgentSummary,
) []session.Session {
	result := slices.Clone(rows)
	byID, byName := indexAgentSummaries(summaries)

	for index := range result {
		if result[index].Origin == session.OriginSSH ||
			result[index].Origin == session.OriginBridge {
			continue
		}

		applyAgentSummaryToSession(&result[index], byID, byName)
	}

	return result
}

func loadAgentSummaries(
	ctx context.Context,
	cfg *config.Config,
	deps Services,
	moves ...agentRelocation,
) ([]session.AgentSummary, AgentLoadTiming, error) {
	if !agentSummariesEnabled(cfg, deps) {
		return nil, AgentLoadTiming{List: 0, Names: 0, Titles: 0, Panes: 0}, nil
	}

	snapshot, err := deps.Agents.LoadAgentSummaries(ctx)
	if err != nil {
		return nil, snapshot.Timing, oops.In("tui").
			Code("load_agents_failed").
			With("operation", "load_agent_summaries").
			Wrap(err)
	}

	return liveAgentSummaries(relocateConfirmedAgents(snapshot, moves)), snapshot.Timing, nil
}

func liveAgentSummaries(snapshot AgentSnapshot) []session.AgentSummary {
	if len(snapshot.Summaries) == 0 || !snapshot.PanesObserved {
		return snapshot.Summaries
	}

	return pruneAgentsWithVanishedPanes(snapshot.Summaries, snapshot.Panes)
}

func agentSummariesEnabled(cfg *config.Config, deps Services) bool {
	return cfg != nil &&
		cfg.AgentSessions.Enabled &&
		(cfg.AgentSessions.PopupCounts ||
			agentDisplayModeEnabled(cfg.Settings.DisplayModes) ||
			seshFormatNeedsAgentSummaries(cfg.Display.SeshFormat)) &&
		deps.Agents != nil
}

func seshFormatNeedsAgentSummaries(format string) bool {
	template, err := display.Compile(display.FormatKindSession, format)
	if err != nil {
		return false
	}

	return template.UsesAny(
		display.FieldAgentTotal,
		display.FieldAgentWorking,
		display.FieldAgentWaiting,
		display.FieldAgentIdle,
		display.FieldAgentUnknown,
		display.FieldAgentStatus,
		display.FieldAgentAge,
		display.FieldAgentDuration,
		display.FieldAgentClock,
	)
}

func agentDisplayModeEnabled(modes []string) bool {
	if len(modes) == 0 {
		return true
	}

	for _, mode := range modes {
		if parseDisplayMode(mode).tree() {
			return true
		}
	}

	return false
}

func indexAgentSummaries(
	summaries []session.AgentSummary,
) (map[string]session.AgentSummary, map[string]session.AgentSummary) {
	byID := make(map[string]session.AgentSummary, len(summaries))
	byName := make(map[string]session.AgentSummary, len(summaries))
	idCounts := make(map[string]int, len(summaries))
	nameCounts := make(map[string]int, len(summaries))

	for _, summary := range summaries {
		if summary.TmuxSessionID != "" {
			idCounts[agentSummaryLookupKey(summary.TmuxServerSocket, summary.TmuxSessionID)]++
		}

		if summary.TmuxSessionName != "" {
			nameCounts[agentSummaryLookupKey(summary.TmuxServerSocket, summary.TmuxSessionName)]++
		}
	}

	for _, summary := range summaries {
		idKey := agentSummaryLookupKey(summary.TmuxServerSocket, summary.TmuxSessionID)
		if summary.TmuxSessionID != "" && idCounts[idKey] == 1 {
			byID[idKey] = summary
		}

		nameKey := agentSummaryLookupKey(summary.TmuxServerSocket, summary.TmuxSessionName)
		if summary.TmuxSessionName != "" && nameCounts[nameKey] == 1 {
			byName[nameKey] = summary
		}
	}

	return byID, byName
}

func applyAgentSummaryToSession(
	row *session.Session,
	byID map[string]session.AgentSummary,
	byName map[string]session.AgentSummary,
) {
	summary, ok := agentSummaryForSession(row, byID, byName)
	if !ok {
		row.AgentTotal = 0
		row.AgentActive = 0
		row.AgentWaiting = 0
		row.AgentFailed = 0
		row.AgentInterrupted = 0
		row.AgentUnknown = 0
		row.AgentIdleSince = time.Time{}
		row.AgentWaitingSince = time.Time{}
		row.AgentActivityChangedAt = time.Time{}
		row.Agents = nil

		return
	}

	row.AgentTotal = summary.Total
	row.AgentActive = summary.Active
	row.AgentWaiting = summary.Waiting
	row.AgentFailed = summary.Failed
	row.AgentInterrupted = summary.Interrupted
	row.AgentUnknown = summary.Unknown
	row.AgentIdleSince = summary.IdleSince
	row.AgentWaitingSince = summary.WaitingSince
	row.AgentActivityChangedAt = summary.ActivityChangedAt
	agentSessions := slices.Clone(summary.Agents)
	retainAgentPositions(agentSessions, row.Agents)
	row.Agents = agentSessions
	slices.SortStableFunc(row.Agents, compareAgentSessions)
}

func compareAgentSessions(left session.AgentSession, right session.AgentSession) int {
	for _, labels := range [][2]string{
		{left.HarnessSession, right.HarnessSession},
		{left.Harness, right.Harness},
		{left.RegistryID, right.RegistryID},
		{left.PaneID, right.PaneID},
	} {
		if byLabel := compareFoldedLabels(labels[0], labels[1]); byLabel != 0 {
			return byLabel
		}
	}

	return 0
}

func agentSummaryForSession(
	row *session.Session,
	byID map[string]session.AgentSummary,
	byName map[string]session.AgentSummary,
) (session.AgentSummary, bool) {
	if row.ID != "" {
		for _, server := range agentSummaryServerLookupKeys(row.TmuxServerSocket) {
			key := agentSummaryLookupKey(server, row.ID)
			if summary, ok := byID[key]; ok && agentSummaryMatchesSession(row, summary) {
				return summary, true
			}
		}
	}

	if row.Name == "" {
		return emptyAgentSummary(), false
	}

	for _, server := range agentSummaryServerLookupKeys(row.TmuxServerSocket) {
		key := agentSummaryLookupKey(server, row.Name)

		summary, ok := byName[key]
		if !ok {
			continue
		}

		if row.ID != "" && summary.TmuxSessionID != "" && summary.TmuxSessionID != row.ID {
			continue
		}

		if agentSummaryMatchesSession(row, summary) {
			return summary, true
		}
	}

	return emptyAgentSummary(), false
}

func emptyAgentSummary() session.AgentSummary {
	var summary session.AgentSummary

	return summary
}

func agentSummaryMatchesSession(row *session.Session, summary session.AgentSummary) bool {
	return row == nil ||
		(sameServerSocket(row.TmuxServerSocket, summary.TmuxServerSocket) &&
			(row.Name == "" ||
				summary.TmuxSessionName == "" ||
				row.Name == summary.TmuxSessionName))
}

func agentSummaryLookupKey(server string, identity string) string {
	server = normalizeServerSocket(server)
	if server == "" {
		return identity
	}

	return server + "\x00" + identity
}

func agentSummaryServerLookupKeys(server string) []string {
	keys := serverSocketLookupKeys(server)
	if len(keys) == 0 {
		return []string{""}
	}

	return append(keys, "")
}

func (m *Model) applySessionRows(result sessionLoadResultMsg) []agentViewStateUpdate {
	selected := m.selectionBeforeCatalogLoad()
	if result.originQueried {
		m.observeOriginLoad(result.originErr)
	}

	if result.originQueried && result.originErr == nil {
		m.originObservation++
		m.originRows = originSessionRows(result.sessions)
	} else if len(m.originRows) == 0 {
		m.originRows = originSessionRows(result.sessions)
	}

	rows := append(nonOriginSessionRows(result.sessions), m.originRows...)

	acceptLoadedRemote := m.acceptsLoadedRemote(result)
	if acceptLoadedRemote {
		m.observeRemoteCatalogLoad(result.remoteErr)

		if result.remoteErr == nil {
			m.remoteCatalog = result.remoteCatalog
		}
	}

	m.sessions = rows
	if !acceptLoadedRemote || result.remoteErr != nil {
		m.sessions = mergeRemoteSessionRows(
			localSessionRows(rows),
			m.remoteCatalog,
			m.config,
			m.state,
			time.Now(),
		)
	}

	if m.acceptsLoadedAgents(result) {
		m.observeAgentSummaryLoad(result.agentSummaryErr)

		if result.agentSummaryErr == nil {
			m.agentSummaries = cloneAgentSummaries(result.agentSummaries)
		}
	} else {
		m.sessions = applyAgentSummaries(m.sessions, m.agentSummaries)
	}

	m.applyLoadedTasks(result)

	session.SortSessions(m.sessions, m.state)

	for index := range m.sessions {
		m.applyCachedAgentGit(&m.sessions[index])
	}

	m.applyCatalogStatus(result.status)
	m.applyRemoteStatus(m.remoteCatalogErr)
	m.applyAgentSummaryStatus(m.agentSummaryErr)

	m.loadingSessions = false
	m.refreshDisplaySessions()
	m.filterSessions()
	m.restoreSelectedSession(selected)
	m.settleInitialAgentSelection()
	m.restoreMovedAgentSelection()

	views := m.recordActiveAgentViews()

	return views
}

func (m *Model) applyLoadedTasks(result sessionLoadResultMsg) {
	staleLoad := result.loadGeneration != 0 && result.loadGeneration < m.sessionLoadGeneration
	if staleLoad {
		return
	}

	if result.inboxLoaded && result.inboxRevision == m.inboxRevision {
		m.observeInboxLoad(result.inboxErr)

		if result.inboxErr == nil {
			m.inbox = result.inbox
		}
	}

	if result.workLoaded {
		m.observeWorkLoad(result.workErr)

		if result.workErr == nil {
			m.work = result.work
		}
	}

	if !result.tasksLoaded {
		return
	}

	m.observeTasksLoad(result.tasksErr)

	if result.tasksErr == nil {
		m.tasks = result.tasks
	}
}

func (m *Model) observeCatalogLoad(err error, failure tuiLogOutcome) {
	observeTUIEpisode(
		m.operationContext(),
		&m.episodes.catalog,
		tuiOperationLoadCatalog,
		err,
		failure,
	)
	m.sessionLoadErr = err
}

func (m *Model) observeRemoteCatalogLoad(err error) {
	observeTUIEpisode(
		m.operationContext(),
		&m.episodes.remoteCatalog,
		tuiOperationLoadRemoteCatalog,
		err,
		tuiLogOutcomeDegradation,
	)
	m.remoteCatalogErr = err
}

func (m *Model) observeAgentSummaryLoad(err error) {
	observeTUIEpisode(
		m.operationContext(),
		&m.episodes.agentSummaries,
		tuiOperationLoadAgentSummaries,
		err,
		tuiLogOutcomeDegradation,
	)
	m.agentSummaryErr = err
}

func (m *Model) observeTasksLoad(err error) {
	observeTUIEpisode(
		m.operationContext(),
		&m.episodes.tasks,
		tuiOperationLoadTasks,
		err,
		tuiLogOutcomeDegradation,
	)
	m.tasksErr = err
}

func (m *Model) observeWorkLoad(err error) {
	observeTUIEpisode(
		m.operationContext(),
		&m.episodes.work,
		tuiOperationLoadWork,
		err,
		tuiLogOutcomeDegradation,
	)
}

func (m *Model) observeInboxLoad(err error) {
	observeTUIEpisode(
		m.operationContext(),
		&m.episodes.inbox,
		tuiOperationLoadInbox,
		err,
		tuiLogOutcomeDegradation,
	)
	m.inboxErr = err
}

func (m *Model) selectionBeforeCatalogLoad() sessionIdentity {
	if m.initialAgentSelectionPending && m.loadingSessions {
		return emptySessionIdentity()
	}

	return m.selectedSessionIdentity()
}

func (m *Model) acceptsLoadedRemote(result sessionLoadResultMsg) bool {
	return !m.remoteCatalogWatchDelivered && result.remoteObservation == m.remoteCatalogObservation
}

func (m *Model) acceptsLoadedAgents(result sessionLoadResultMsg) bool {
	return result.agentObservation == m.agentSummaryObservation
}

func originSessionRows(rows []session.Session) []session.Session {
	var origin []session.Session

	for _, row := range rows {
		if row.Origin == session.OriginBridge {
			origin = append(origin, row)
		}
	}

	return origin
}

func nonOriginSessionRows(rows []session.Session) []session.Session {
	result := make([]session.Session, 0, len(rows))
	for _, row := range rows {
		if row.Origin != session.OriginBridge {
			result = append(result, row)
		}
	}

	return result
}

func (m *Model) handleOriginSessions(msg originSessionsMsg) {
	if msg.observation != m.originObservation {
		return
	}

	m.observeOriginLoad(msg.err)

	if msg.err != nil {
		return
	}

	selected := m.selectedSessionIdentity()
	m.originRows = msg.rows
	m.sessions = append(nonOriginSessionRows(m.sessions), msg.rows...)
	session.SortSessions(m.sessions, m.state)
	m.refreshDisplaySessions()
	m.filterSessions()
	m.restoreSelectedSession(selected)
}

func (m *Model) observeOriginLoad(err error) {
	observeTUIEpisode(
		m.operationContext(),
		&m.episodes.origin,
		tuiOperationLoadOriginSessions,
		err,
		tuiLogOutcomeDegradation,
	)
	m.originLoadErr = err
}

func (m *Model) startRemoteCatalogWatchCommand() tea.Cmd {
	if !remoteSessionsEnabled(m.config, m.deps) || m.deps.RemoteWatcher == nil ||
		m.remoteCatalogWatchStarted {
		return nil
	}

	m.remoteCatalogWatchStarted = true
	watcher := m.deps.RemoteWatcher
	updates := m.remoteCatalogUpdates
	ctx := m.operationContext()

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		watchErr := watcher.WatchRemoteCatalog(ctx, func(catalog RemoteCatalog, err error) {
			select {
			case updates <- remoteCatalogMsg{catalog: catalog, err: err}:
			case <-ctx.Done():
			}
		})

		if watchErr != nil && ctx.Err() == nil {
			select {
			case updates <- remoteCatalogMsg{
				catalog: RemoteCatalog{GeneratedAt: time.Time{}, Connections: nil},
				err:     watchErr,
			}:
			case <-ctx.Done():
			}
		}

		return nil
	}
}

func (m *Model) waitRemoteCatalogUpdateCommand() tea.Cmd {
	updates := m.remoteCatalogUpdates
	ctx := m.operationContext()

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		select {
		case <-ctx.Done():
			return nil
		case msg := <-updates:
			return msg
		}
	}
}

func (m *Model) handleRemoteCatalog(msg remoteCatalogMsg) {
	m.remoteCatalogObservation++
	m.observeRemoteCatalogLoad(msg.err)

	if msg.err != nil {
		m.applyRemoteStatus(msg.err)

		return
	}

	m.remoteCatalog = msg.catalog
	m.remoteCatalogWatchDelivered = true
	m.applyRemoteStatus(nil)

	selected := m.selectedSessionIdentity()
	m.sessions = mergeRemoteSessionRows(
		localSessionRows(m.sessions),
		m.remoteCatalog,
		m.config,
		m.state,
		time.Now(),
	)
	m.refreshDisplaySessions()
	m.filterSessions()
	m.restoreSelectedSession(selected)
}

func localSessionRows(rows []session.Session) []session.Session {
	result := make([]session.Session, 0, len(rows))

	for _, row := range rows {
		if row.Origin == session.OriginSSH {
			continue
		}

		result = append(result, row)
	}

	return result
}

func (m *Model) handleAgentSummaries(msg agentSummariesMsg) tea.Cmd {
	if msg.polled && msg.observation != m.agentSummaryObservation {
		return nil
	}

	if msg.revision != 0 && msg.revision <= m.agentSummaryRevision {
		return nil
	}

	if msg.snapshot != nil && msg.err == nil {
		m.agentRelocations = pendingAgentRelocations(*msg.snapshot, m.agentRelocations)
		msg.summaries = liveAgentSummaries(
			relocateConfirmedAgents(*msg.snapshot, m.agentRelocations),
		)
	}

	m.agentSummaryObservation++
	if msg.revision != 0 {
		m.agentSummaryRevision = msg.revision
	}

	m.observeAgentSummaryLoad(msg.err)

	if msg.err != nil {
		m.applyAgentSummaryStatus(msg.err)

		return nil
	}

	m.applyAgentSummaryStatus(nil)

	m.agentSummaries = cloneAgentSummaries(msg.summaries)
	m.applyAgentSummaries(m.agentSummaries)
	views := m.recordActiveAgentViews()

	return m.persistAgentViewsCommand(views)
}

func cloneAgentSummaries(summaries []session.AgentSummary) []session.AgentSummary {
	result := slices.Clone(summaries)
	for index := range result {
		result[index].Agents = slices.Clone(result[index].Agents)
	}

	return result
}

func (m *Model) applyAgentSummaries(summaries []session.AgentSummary) {
	selected := m.selectedSessionIdentity()
	byID, byName := indexAgentSummaries(summaries)

	for index := range m.sessions {
		row := &m.sessions[index]
		if row.Origin == session.OriginSSH || row.Origin == session.OriginBridge {
			continue
		}

		applyAgentSummaryToSession(row, byID, byName)
		m.applyCachedAgentGit(row)
	}

	m.refreshDisplaySessions()
	m.filterSessions()
	m.restoreSelectedSession(selected)
	m.settleInitialAgentSelection()
	m.restoreMovedAgentSelection()
}

func (m *Model) recordActiveAgentViews() []agentViewStateUpdate {
	var views []agentViewStateUpdate

	for index := range m.sessions {
		row := &m.sessions[index]
		if row.Origin == session.OriginSSH || row.Origin == session.OriginBridge || row.ID == "" {
			continue
		}

		for _, agent := range row.Agents {
			if !m.hasActiveAgentView(*row, agent) {
				continue
			}

			if m.state != nil {
				m.state.RecordAgentView(row.SemanticIdentity(), agent.PaneID)
			}

			views = append(views, agentViewStateUpdate{
				identity: row.SemanticIdentity(),
				paneID:   agent.PaneID,
			})
		}
	}

	return views
}

func (m *Model) persistAgentViewsCommand(views []agentViewStateUpdate) tea.Cmd {
	if len(views) == 0 {
		return nil
	}

	deferred := make([]AgentView, 0, len(views))
	for _, view := range views {
		deferred = append(deferred, AgentView{Session: view.identity, PaneID: view.paneID})
	}

	if m.deps.State.DeferAgentViews(deferred) {
		return nil
	}

	ctx := m.operationContext()

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		if err := m.saveState(ctx, func(current *session.State) {
			for _, view := range views {
				current.RecordAgentView(view.identity, view.paneID)
			}
		}); err != nil {
			return stateUpdateResultMsg{err: err}
		}

		return stateUpdateResultMsg{err: nil}
	}
}

func (m *Model) loadInitialSessionsCommand() tea.Cmd {
	ctx := m.operationContext()
	cfg := m.config
	deps := m.deps
	includeInbox := m.displayMode == displayModeInbox && inboxModeEnabled(cfg)
	gitEnabled := m.agentGitEnabled()
	cachePath := agentGitCachePath()
	customFieldNames := m.customFieldNames()
	m.sessionLoadGeneration++
	loadGeneration := m.sessionLoadGeneration
	remoteObservation := m.remoteCatalogObservation
	agentObservation := m.agentSummaryObservation
	inboxRevision := m.inboxRevision

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		var (
			result           sessionLoadResultMsg
			agentGit         map[string]agentGitCacheEntry
			customFieldCache map[string]map[string]fields.CacheEntry
			loaders          sync.WaitGroup
		)

		loaders.Go(func() {
			result = loadInitialSessionRows(ctx, cfg, deps, includeInbox)
			if finisher, ok := deps.Catalog.(InitialLoadFinisher); ok {
				finisher.FinishInitialLoad()
			}
		})

		if gitEnabled {
			loaders.Go(func() {
				agentGit = readAgentGitCache(cachePath)
			})
		}

		if len(customFieldNames) > 0 {
			loaders.Go(func() {
				customFieldCache = readCustomFieldCaches(customFieldNames)
			})
		}

		loaders.Wait()

		result.remoteObservation = remoteObservation
		result.agentObservation = agentObservation
		result.inboxRevision = inboxRevision
		result.loadGeneration = loadGeneration
		result.agentGit = agentGit
		result.customFieldCache = customFieldCache

		return result
	}
}

func (m *Model) loadInboxDataCommand() tea.Cmd {
	if !inboxModeEnabled(m.config) || m.inboxDataPending {
		return nil
	}

	if m.deps.Tasks == nil && m.deps.Work == nil && m.deps.Inbox == nil {
		return nil
	}

	m.inboxDataPending = true
	ctx := m.operationContext()
	deps := m.deps
	inboxRevision := m.inboxRevision
	loadGeneration := m.sessionLoadGeneration

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		var (
			msg     inboxDataLoadedMsg
			loaders sync.WaitGroup
		)

		msg.inboxRevision = inboxRevision
		msg.loadGeneration = loadGeneration

		if deps.Tasks != nil {
			msg.tasksLoaded = true

			loaders.Go(func() {
				msg.tasks, msg.tasksErr = deps.Tasks.LoadTasks(ctx)
			})
		}

		if deps.Work != nil {
			msg.workLoaded = true

			loaders.Go(func() {
				msg.work, msg.workErr = deps.Work.LoadWork(ctx)
			})
		}

		if deps.Inbox != nil {
			msg.inboxLoaded = true

			loaders.Go(func() {
				msg.inbox, msg.inboxErr = deps.Inbox.LoadInbox(ctx)
			})
		}

		loaders.Wait()

		return msg
	}
}

func (m *Model) handleInboxDataLoaded(msg inboxDataLoadedMsg) tea.Cmd {
	m.inboxDataPending = false

	if msg.loadGeneration != m.sessionLoadGeneration {
		return nil
	}

	if msg.inboxLoaded && msg.inboxRevision == m.inboxRevision {
		m.observeInboxLoad(msg.inboxErr)

		if msg.inboxErr == nil {
			m.inbox = msg.inbox
		}
	}

	if msg.workLoaded {
		m.observeWorkLoad(msg.workErr)

		if msg.workErr == nil {
			m.work = msg.work
		}
	}

	if msg.tasksLoaded {
		m.observeTasksLoad(msg.tasksErr)

		if msg.tasksErr == nil {
			m.tasks = msg.tasks
		}
	}

	if m.displayMode == displayModeInbox {
		selected := m.selectedSessionIdentity()
		m.refreshDisplaySessions()
		m.filterSessions()
		m.restoreSelectedSession(selected)
	}

	return tea.Batch(
		m.loadAgentGitCommand(),
		m.syncTasksCommand(),
		m.syncWorkCommand(),
		m.taskRunTickCommand(false),
	)
}

func (m *Model) loadOriginSessionsCommand() tea.Cmd {
	if m.deps.OriginBridge == nil {
		return nil
	}

	ctx := m.operationContext()
	bridge := m.deps.OriginBridge
	observation := m.originObservation

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		queryCtx, cancel := context.WithTimeout(ctx, originInitialDiscoveryTimeout)
		defer cancel()

		_, rows, err := bridge.LoadOriginSessions(queryCtx)

		return originSessionsMsg{rows: rows, observation: observation, err: err}
	}
}

func (m *Model) loadAgentSummariesCommand() tea.Cmd {
	if !m.agentSummaryRefreshEnabled() {
		return nil
	}

	ctx := m.operationContext()
	cfg := m.config
	deps := m.deps
	observation := m.agentSummaryObservation
	moves := slices.Clone(m.agentRelocations)

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		summaries, _, err := loadAgentSummaries(ctx, cfg, deps, moves...)

		return agentSummariesMsg{
			summaries:   summaries,
			snapshot:    nil,
			revision:    0,
			polled:      true,
			observation: observation,
			err:         err,
		}
	}
}

func (m *Model) startAgentSummaryWatchCommand() tea.Cmd {
	if m.deps.AgentWatcher == nil || m.agentSummaryWatchStarted || !m.agentSummaryWatchEnabled() {
		return nil
	}

	m.agentSummaryWatchStarted = true
	watcher := m.deps.AgentWatcher
	updates := m.agentSummaryUpdates
	ctx := m.operationContext()
	pollAvailable := m.agentSummaryRefreshEnabled()

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		watchErr := watcher.WatchAgentSummaries(
			ctx,
			func(revision uint64, snapshot AgentSnapshot, err error) error {
				summaries := snapshot.Summaries
				if err == nil {
					summaries = liveAgentSummaries(snapshot)
				}

				snapshot.Summaries = cloneAgentSummaries(snapshot.Summaries)
				snapshot.Panes = slices.Clone(snapshot.Panes)

				select {
				case updates <- agentSummariesMsg{
					summaries:   summaries,
					snapshot:    &snapshot,
					revision:    revision,
					polled:      false,
					observation: 0,
					err:         err,
				}:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		)

		if shouldReportAgentWatchError(ctx, watchErr, pollAvailable) {
			select {
			case updates <- agentSummariesMsg{
				summaries:   nil,
				snapshot:    nil,
				revision:    0,
				polled:      false,
				observation: 0,
				err:         watchErr,
			}:
			case <-ctx.Done():
			}
		}

		return nil
	}
}

func shouldReportAgentWatchError(ctx context.Context, err error, pollAvailable bool) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}

	return !pollAvailable || !errors.Is(err, agents.ErrRegistryUnavailable)
}

func (m *Model) waitAgentSummaryUpdateCommand() tea.Cmd {
	updates := m.agentSummaryUpdates
	ctx := m.operationContext()

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		select {
		case <-ctx.Done():
			return nil
		case msg := <-updates:
			return msg
		}
	}
}

func (m *Model) agentSummaryWatchEnabled() bool {
	return agentSummariesEnabled(m.config, m.deps)
}

func (m *Model) logPopupLoadShown(timing *sessionLoadTiming) {
	now := time.Now()

	switch m.popupStartup {
	case popupStartupWaiting:
		if m.deferFirstFrameLog {
			loaders := *timing
			m.pendingFirstFrame = &pendingFirstFrame{
				readyAt:   now,
				appliedAt: time.Time{},
				loaders:   &loaders,
				rowsShown: false,
			}

			return
		}

		logTUIFirstFrame(
			m.operationContext(),
			firstFrameTimingAt(m.initializedAt, m.launchedAt, timing, now),
		)
	case popupStartupLoading:
		if m.deferFirstFrameLog {
			loaders := *timing
			m.pendingFirstFrame = &pendingFirstFrame{
				readyAt:   now,
				appliedAt: time.Time{},
				loaders:   &loaders,
				rowsShown: true,
			}

			return
		}

		logTUIRowsShown(m.operationContext(), now.Sub(m.initializedAt), 0, 0, false, timing)
	case popupStartupContent:
	}
}

func (m *Model) markPopupLoadApplied() {
	if m.pendingFirstFrame != nil && m.pendingFirstFrame.appliedAt.IsZero() {
		m.pendingFirstFrame.appliedAt = time.Now()
	}
}

func (m *Model) handleSessionLoadResult(msg sessionLoadResultMsg) tea.Cmd {
	if msg.moveObservation != m.tabMoveObservation {
		return nil
	}

	m.logPopupLoadShown(&msg.timing)

	m.popupStartup = popupStartupContent

	if m.loadingSessions {
		m.agentGit = msg.agentGit
	}

	if msg.catalogErr != nil && len(msg.sessions) == 0 {
		cmd := m.handleCatalogLoadFailure(msg.catalogErr)
		m.markPopupLoadApplied()

		return cmd
	}

	m.observeCatalogLoad(msg.catalogErr, tuiLogOutcomeDegradation)

	wasLoading := m.loadingSessions
	cachedGit := wasLoading && msg.agentGit != nil

	m.seedCustomFieldCaches(msg.customFieldCache)

	views := m.applySessionRows(msg)
	if cachedGit {
		m.providerRunner.Publish(providers.Git, m.gitProviderRows(m.agentGit))
	}

	m.markPopupLoadApplied()

	commands := []tea.Cmd{
		m.persistAgentViewsCommand(views),
		m.loadAgentGitCommand(),
		m.loadEvidenceCommand(),
		m.loadResourceCommand(),
		m.loadGHCommand(),
		m.syncTasksCommand(),
		m.syncWorkCommand(),
		m.taskRunTickCommand(false),
		m.assignLoadedSessionKeys(msg.catalogErr == nil && msg.status != session.StatusPartial),
	}

	if wasLoading {
		commands = append(commands, m.initialLoadFollowups(msg)...)
	}

	return tea.Batch(commands...)
}

func (m *Model) handleCatalogLoadFailure(catalogErr error) tea.Cmd {
	m.observeCatalogLoad(catalogErr, tuiLogOutcomeFailure)

	wasLoading := m.loadingSessions
	m.setErrorStatusf("Failed to load sessions: %v", catalogErr)
	m.loadingSessions = false

	if !wasLoading {
		return nil
	}

	cmds := m.startDeferredAgentWatchCommands()
	if len(cmds) == 0 {
		return nil
	}

	return tea.Batch(cmds...)
}

func (m *Model) startDeferredAgentWatchCommands() []tea.Cmd {
	command := m.startAgentSummaryWatchCommand()
	if command == nil {
		return nil
	}

	return []tea.Cmd{command, m.waitAgentSummaryUpdateCommand()}
}

func (m *Model) initialLoadFollowups(msg sessionLoadResultMsg) []tea.Cmd {
	var followups []tea.Cmd

	if !msg.tasksLoaded && !msg.workLoaded && !msg.inboxLoaded {
		if cmd := m.loadInboxDataCommand(); cmd != nil {
			followups = append(followups, cmd)
		}
	}

	followups = append(followups, m.startDeferredAgentWatchCommands()...)

	return followups
}

func (m *Model) refreshSessions() tea.Cmd {
	ctx := m.operationContext()
	cfg := m.config
	deps := m.deps
	m.sessionLoadGeneration++
	loadGeneration := m.sessionLoadGeneration
	remoteObservation := m.remoteCatalogObservation
	agentObservation := m.agentSummaryObservation
	moveObservation := m.tabMoveObservation
	inboxRevision := m.inboxRevision
	moves := slices.Clone(m.agentRelocations)

	m.loadingSessions = true
	m.invalidateAgentGit()
	m.providerRunner.Invalidate(providers.Resource)

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		result := loadSessionRows(ctx, cfg, deps, moves...)
		result.remoteObservation = remoteObservation
		result.agentObservation = agentObservation
		result.moveObservation = moveObservation
		result.inboxRevision = inboxRevision
		result.loadGeneration = loadGeneration

		return result
	}
}

func (m *Model) agentSummaryRefreshEnabled() bool {
	return agentSummariesEnabled(m.config, m.deps) && m.config.AgentSessions.RefreshInterval != ""
}

func (m *Model) agentSummaryTickCommand() tea.Cmd {
	if !m.agentSummaryRefreshEnabled() {
		return nil
	}

	interval, err := time.ParseDuration(m.config.AgentSessions.RefreshInterval)
	if err != nil || interval <= 0 {
		return nil
	}

	return tea.Tick(interval, func(time.Time) tea.Msg { return agentSummaryTickMsg{} })
}

func (m *Model) agentClockTickCommand() tea.Cmd {
	definition, _ := providers.DefinitionFor(providers.Clock)
	if !agentSummariesEnabled(m.config, m.deps) ||
		(!m.sessionFormats.agentRowsUseAny(definition.Fields...) &&
			!m.sessionFormats.agentRowsUseAny(display.FieldAgentPromptAge) &&
			!m.sessionFormats.agentRowsUseWidget("spinner")) {
		return nil
	}

	return tea.Tick(
		definition.Cadence.Interval,
		func(time.Time) tea.Msg { return agentClockTickMsg{} },
	)
}

func (m *Model) handleRefresh() {
	if err := m.loadSessions(); err != nil {
		m.setErrorStatusf("Failed to refresh sessions: %v", err)
	}
}

func (m *Model) applyCatalogStatus(status session.CatalogStatus) {
	if status == session.StatusPartial {
		m.setDegradedSource(
			degradedSourceCatalog,
			"Session list is incomplete: some sources could not be read",
		)

		return
	}

	m.clearDegradedSource(degradedSourceCatalog)
}

func (m *Model) applyRemoteStatus(err error) {
	if err == nil || !remoteSessionsEnabled(m.config, m.deps) {
		m.clearDegradedSource(degradedSourceRemote)

		return
	}

	m.setDegradedSource(
		degradedSourceRemote,
		"Remote sessions unavailable: cache could not be read",
	)
}

func (m *Model) applyAgentSummaryStatus(err error) {
	if err == nil || !agentSummariesEnabled(m.config, m.deps) {
		m.clearDegradedSource(degradedSourceAgents)

		return
	}

	m.setDegradedSource(
		degradedSourceAgents,
		"Agent status unavailable: inventory could not be read",
	)
}

func inboxModeEnabled(cfg *config.Config) bool {
	return slices.Contains(configuredDisplayModes(cfg), displayModeInbox)
}
