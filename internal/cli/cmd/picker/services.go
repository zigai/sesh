//go:build linux || darwin

package picker

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/zigai/aht/v2/pkg/aht"
	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"
	gotmux "github.com/zigai/gotmux/tmux"
	"golang.org/x/sync/singleflight"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/inbox"
	"github.com/zigai/sesh/internal/logging"
	remotepkg "github.com/zigai/sesh/internal/remote"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/snapshot/store"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/tui"
	"github.com/zigai/sesh/internal/work"
)

var errPickerTargetChanged = errors.New("selected session changed since it was observed")

type RemoteServices struct {
	Catalog      tui.RemoteCatalogSource
	Watcher      tui.RemoteCatalogWatcher
	Peer         action.Dispatcher
	Attach       tui.RemoteAttacher
	OriginBridge tui.OriginBridgeService
	Origin       action.Dispatcher
}

type RemoteFactory func(context.Context, *config.Config, string) (RemoteServices, error)

type services struct {
	workspace        app.Workspace
	server           *gotmux.Server
	workingDir       string
	clientName       string
	tmuxVars         gotmux.TmuxVars
	currentPane      string
	currentSessionID string
	popupChild       bool
	repository       *app.Repository
	agentStore       agents.SnapshotSource
	sessionNames     transcriptNameCache
	titles           titleCache
	//exhaustruct:optional
	sharedNames *transcriptNameCache
	//exhaustruct:optional
	sharedTitles *titleCache
	//exhaustruct:optional
	daemonCache  *daemonCache
	panes        singleflight.Group
	initialReads *initialReads
	workflow     *session.Workflow
	actions      action.Router
	local        *app.Local
	remote       RemoteServices
	//exhaustruct:optional
	viewsMu       sync.Mutex
	deferredViews []tui.AgentView
	//exhaustruct:optional
	panesEpisodeMu sync.Mutex
	//exhaustruct:optional
	panesEpisode logging.Episode
	//exhaustruct:optional
	prLookups work.PRLookupLog
}

type unreadableSnapshots struct {
	err error
}

type invokingOriginBridge struct {
	parent *services
	inner  tui.OriginBridgeService
}

type invokingOriginDispatcher struct {
	parent *services
	inner  action.Dispatcher
}

func AgentSummaries(observed []agents.AgentSession) []session.AgentSummary {
	return agentSummaries(observed)
}

func (s *services) Close() error {
	if s.initialReads != nil {
		s.initialReads.finish()
	}

	repositoryErr := s.repository.Close()
	if repositoryErr != nil {
		return oops.In("cli").With("operation", "close_repository").Wrap(repositoryErr)
	}

	return nil
}

func (s *services) FinishInitialLoad() {
	if s.initialReads != nil {
		s.initialReads.release()
	}
}

func (bridge invokingOriginBridge) LoadOriginSessions(
	ctx context.Context,
) (string, []session.Session, error) {
	return bridge.inner.LoadOriginSessions(bridge.parent.withInvokingClient(ctx))
}

func (dispatcher invokingOriginDispatcher) Accepts(at action.Location, id action.ID) bool {
	return dispatcher.inner.Accepts(at, id)
}

func (dispatcher invokingOriginDispatcher) Dispatch(
	ctx context.Context,
	invocation action.Invocation,
) (any, error) {
	return dispatcher.inner.Dispatch(dispatcher.parent.withInvokingClient(ctx), invocation)
}

func (s *services) TUIServices() tui.Services {
	return tui.Services{
		Catalog:          s,
		Detector:         s,
		Enterer:          s,
		Actions:          s.actions,
		Panes:            s,
		Agents:           s,
		Tasks:            s,
		Work:             s,
		Inbox:            s,
		Evidence:         s,
		AgentWatcher:     s,
		Remote:           s.remote.Catalog,
		RemoteWatcher:    s.remote.Watcher,
		RemoteAttach:     s.remote.Attach,
		RemoteOpen:       s,
		OriginBridge:     s.originBridge(),
		WorkingDirectory: s,
		State:            s,
	}
}

func (s *services) LoadTasks(ctx context.Context) ([]task.Live, error) {
	if live, handled, err := s.loadTasksFromInitialReads(ctx); handled {
		return live, err
	}

	live, err := task.Inventory(ctx, s.server, task.NewStore(s.workspace.Tasks))
	if err != nil {
		return nil, oops.In("cli").With("operation", "load_tasks").Wrap(err)
	}

	return live, nil
}

func (s *services) LoadWork(ctx context.Context) ([]work.Item, error) {
	if s.daemonCache != nil {
		items, err := s.daemonCache.loadWork(ctx)
		if err != nil {
			return nil, oops.In("cli").With("operation", "load_work").Wrap(err)
		}

		return items, nil
	}

	state, err := work.NewStore(s.workspace.Work).Load(ctx)
	if err != nil {
		return nil, oops.In("cli").With("operation", "load_work").Wrap(err)
	}

	return state.Items, nil
}

func (s *services) SyncWork(ctx context.Context) (bool, error) {
	prLog := &s.prLookups

	if s.daemonCache != nil {
		if !s.daemonCache.shouldSyncWork(time.Now()) {
			return false, nil
		}

		prLog = &s.daemonCache.prLookups
	}

	changed, err := work.Sync(ctx, work.NewStore(s.workspace.Work), prLog)
	if err != nil {
		return changed, oops.In("cli").With("operation", "sync_work").Wrap(err)
	}

	return changed, nil
}

func (s *services) LoadInbox(ctx context.Context) (inbox.State, error) {
	if s.daemonCache != nil {
		state, err := s.daemonCache.loadInbox(ctx)
		if err != nil {
			return state, oops.In("cli").With("operation", "load_inbox").Wrap(err)
		}

		return state, nil
	}

	state, err := inbox.NewStore(s.workspace.Inbox).Load(ctx)
	if err != nil {
		return state, oops.In("cli").With("operation", "load_inbox").Wrap(err)
	}

	return state, nil
}

func (s *services) UpdateInbox(
	ctx context.Context,
	change func(*inbox.State) error,
) (inbox.State, error) {
	state, err := inbox.NewStore(s.workspace.Inbox).Update(ctx, change)
	if err != nil {
		return state, oops.In("cli").With("operation", "update_inbox").Wrap(err)
	}

	return state, nil
}

func (s *services) LastReport(ctx context.Context, agent session.AgentSession) (string, error) {
	if agent.Host != "" {
		connection, ok := s.remoteConnection(agent.Host)
		if !ok {
			return "", oops.In("cli").
				With("operation", "read_remote_last_report").
				With("connection_id", agent.Host).
				Wrap(remotepkg.ErrConnectionChanged)
		}

		text, err := remotepkg.FetchPeerReport(
			ctx,
			s.workspace.Config.Remote,
			connection,
			remotepkg.ReportRequest{
				Version:     remotepkg.ProtocolVersion,
				Harness:     agent.Harness,
				SessionID:   agent.SessionID,
				SessionPath: agent.SessionPath,
			},
		)
		if err != nil {
			return "", oops.In("cli").With("operation", "read_remote_last_report").Wrap(err)
		}

		return text, nil
	}

	// A harness writes the transcript with the conversation's first message, so none means no
	// report yet.
	if _, err := os.Stat(agent.SessionPath); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}

	catalog := history.Catalog{
		Sources: []history.Source{
			{Harness: registry.Harness(agent.Harness), Path: agent.SessionPath},
		},
		IndexPath: "",
		Progress:  nil,
	}

	message, _, err := catalog.LastMessage(ctx, agent.SessionID, "assistant")
	if err != nil {
		return "", oops.In("cli").With("operation", "read_last_report").Wrap(err)
	}

	return message.Text, nil
}

func (s *services) OpenRemote(ctx context.Context, connectionID string, target string) error {
	connection, ok := s.remoteConnection(connectionID)
	if !ok {
		return oops.In("cli").
			With("operation", "open_remote_evidence").
			With("connection_id", connectionID).
			Wrap(remotepkg.ErrConnectionChanged)
	}

	if err := remotepkg.OpenRemoteTarget(ctx, connection.Host, remotepkg.OpenTarget{
		Target: target,
		Line:   0,
		Column: 0,
	}); err != nil {
		return oops.In("cli").With("operation", "open_remote_evidence").Wrap(err)
	}

	return nil
}

func (s *services) SyncTasks(ctx context.Context, titles map[string]string) (bool, error) {
	changed, err := s.local.SyncTasks(ctx, titles)
	if err != nil {
		return changed, oops.In("cli").With("operation", "sync_tasks").Wrap(err)
	}

	return changed, nil
}

func (s *services) LoadCatalog(ctx context.Context) (session.CatalogResult, error) {
	if s.workspace.Repository == "" {
		return s.listCatalog(ctx, nil)
	}

	// The first frame must not wait on a concurrent save's commit or on the durable open's fsync.
	view, err := store.OpenView(ctx, s.workspace.Repository)
	if err != nil {
		return s.listCatalog(ctx, unreadableSnapshots{err: err})
	}

	result, err := s.listCatalog(ctx, view)
	if closeErr := view.Close(); closeErr != nil {
		err = errors.Join(
			err,
			oops.In("cli").With("operation", "close_repository_view").Wrap(closeErr),
		)
	}

	return result, err
}

func (u unreadableSnapshots) ReadCurrentListing(context.Context) (store.Listing, error) {
	return store.Listing{}, u.err
}

func (u unreadableSnapshots) ReadListing(context.Context, string) (store.Listing, error) {
	return store.Listing{}, u.err
}

func (s *services) TmuxIsInsideTmux() bool {
	return s.popupChild || strings.TrimSpace(s.tmuxVars.TMUX) != ""
}

func (s *services) EnterSession(
	ctx context.Context,
	target session.Session,
) (tui.EnterOutcome, error) {
	if err := revalidatePickerLiveTarget(ctx, s.server, target); err != nil {
		return enterOutcome(target.Name, tui.EnterCompleted, false), err
	}

	outcome := enterOutcome(target.Name, deferredEnterAction(s.TmuxIsInsideTmux()), false)
	outcome.Target = clonePickerTarget(target)

	return outcome, nil
}

func (s *services) TmuxActivatePane(
	ctx context.Context,
	target session.Session,
	paneID string,
) error {
	return s.activatePane(ctx, target, paneID, "")
}

func (s *services) TmuxPaneLocations(ctx context.Context) ([]tui.PaneLocation, error) {
	value, err, _ := s.panes.Do("panes", func() (any, error) {
		return s.observePaneLocations(ctx)
	})
	if err != nil {
		return nil, err
	}

	locations, _ := value.([]tui.PaneLocation)

	return locations, nil
}

func (s *services) LoadAgentSummaries(ctx context.Context) (tui.AgentSnapshot, error) {
	var (
		observed []agents.AgentSession
		listed   time.Duration
		err      error
		used     bool
	)

	if s.daemonCache != nil {
		if cached, ok := s.daemonCache.cachedAgents(); ok {
			observed = cached
			used = true
		}
	}

	if !used && s.initialReads != nil {
		observed, listed, used, err = s.initialReads.takeAgents(ctx)
	}

	if !used && err == nil {
		started := time.Now()
		observed, err = agents.LoadLiveAgents(ctx, s.agentStore)
		listed = time.Since(started)
	}

	if err != nil {
		var failed tui.AgentSnapshot

		failed.Timing.List = listed

		return failed, oops.In("cli").With("operation", "load_picker_agents").Wrap(err)
	}

	snapshot := s.agentSnapshot(ctx, observed)
	snapshot.Timing.List = listed

	if s.daemonCache != nil && len(observed) > 0 {
		s.daemonCache.requestTitleRefresh()
	}

	return snapshot, nil
}

func (s *services) WatchAgentSummaries(
	ctx context.Context,
	publish func(revision uint64, snapshot tui.AgentSnapshot, err error) error,
) error {
	if s.daemonCache != nil {
		updates, unsubscribe := s.daemonCache.subscribeAgents()
		defer unsubscribe()

		for {
			select {
			case <-ctx.Done():
				return nil
			case event := <-updates:
				if err := publish(
					event.revision,
					s.agentSnapshot(ctx, event.observed),
					nil,
				); err != nil {
					return oops.In("cli").With("operation", "watch_picker_agents").Wrap(err)
				}
			}
		}
	}

	var filter aht.Filter

	err := s.agentStore.Watch(ctx, filter, func(snapshot aht.StateSnapshot) error {
		return publish(
			snapshot.Revision,
			s.agentSnapshot(ctx, agents.ObservedAgentSessions(snapshot.Sessions)),
			nil,
		)
	})
	if err != nil {
		return oops.In("cli").With("operation", "watch_picker_agents").Wrap(err)
	}

	return nil
}

func (s *services) GetWorkingDirectory() (string, error) {
	if s.workingDir != "" {
		return s.workingDir, nil
	}

	directory, err := os.Getwd()
	if err != nil {
		return "", oops.In("cli").With("operation", "picker_working_directory").Wrap(err)
	}

	return directory, nil
}

func (s *services) UpdateModelState(ctx context.Context, update session.StateUpdate) error {
	_, err := session.UpdateState(ctx, s.workspace.History, update)
	if err != nil {
		return oops.In("cli").With("operation", "update_picker_state").Wrap(err)
	}

	return nil
}

func (s *services) DeferAgentViews(views []tui.AgentView) bool {
	if !s.popupChild {
		return false
	}

	// The invoking process records these with its switch, so the popup never waits on a history
	// write.
	s.viewsMu.Lock()
	defer s.viewsMu.Unlock()

	for _, view := range views {
		index := slices.IndexFunc(s.deferredViews, func(existing tui.AgentView) bool {
			return existing.Session == view.Session && existing.PaneID == view.PaneID
		})
		if index >= 0 {
			s.deferredViews = slices.Delete(s.deferredViews, index, index+1)
		}

		s.deferredViews = append(s.deferredViews, view)
	}

	if excess := len(s.deferredViews) - handoffMaxAgentViews; excess > 0 {
		s.deferredViews = slices.Delete(s.deferredViews, 0, excess)
	}

	return true
}

func newServices(
	ctx context.Context,
	workspace app.Workspace,
	streams gotmux.Streams,
	remote RemoteServices,
) (*services, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	server, err := workspace.OpenTmux()
	if err != nil {
		return nil, err
	}

	agentStore := workspace.AgentSource()
	repository := app.NewRepository(workspace.Repository)
	local := app.NewLocal(app.LocalOptions{
		Config:             workspace.Config,
		Server:             server,
		Repository:         repository,
		LeaseRoot:          workspace.LeaseRoot,
		HistoryPath:        workspace.History,
		AgentSource:        agentStore,
		Streams:            streams,
		Source:             "picker",
		DeferSwitchHistory: true,
		TaskLedger:         workspace.Tasks,
		WorkState:          workspace.Work,
		WorktreeDir:        workspace.WorktreeDir,
	})

	svc := &services{
		workspace:  workspace,
		server:     server,
		workingDir: "",
		clientName: os.Getenv(clientEnvironment),
		tmuxVars: gotmux.TmuxVars{
			TMUX:     os.Getenv("TMUX"),
			TMUXPane: os.Getenv("TMUX_PANE"),
		},
		currentPane:      "",
		currentSessionID: "",
		popupChild:       false,
		repository:       repository,
		agentStore:       agentStore,
		sessionNames:     transcriptNameCache{restored: false, cache: nil},
		titles:           titleCache{restored: false, cache: nil, inflight: singleflight.Group{}},
		panes:            singleflight.Group{},
		initialReads:     nil,
		workflow:         local.Workflow(),
		actions:          action.Router{Local: local, Peer: remote.Peer, Origin: remote.Origin},
		local:            local,
		remote:           remote,
		deferredViews:    nil,
	}
	svc.bindOriginActions()

	return svc, nil
}

func enterOutcome(name string, enterAction tui.EnterAction, restored bool) tui.EnterOutcome {
	var target session.Session

	return tui.EnterOutcome{
		SessionName: name,
		Action:      enterAction,
		Restored:    restored,
		Target:      target,
	}
}

func deferredEnterAction(insideTmux bool) tui.EnterAction {
	if insideTmux {
		return tui.EnterNeedsSwitch
	}

	return tui.EnterNeedsAttach
}

func revalidatePickerLiveTarget(
	ctx context.Context,
	server *gotmux.Server,
	target session.Session,
) error {
	if target.Kind != session.KindLive || target.Origin != session.OriginLocal || target.ID == "" {
		return errPickerTargetChanged
	}

	rows, err := session.ListLive(ctx, server, "")
	if err != nil {
		return oops.In("cli").With("operation", "revalidate_picker_session").Wrap(err)
	}

	for _, row := range rows {
		if row.ID == target.ID && row.RuntimeKey() == target.RuntimeKey() {
			return nil
		}
	}

	return errPickerTargetChanged
}

func findPickerLiveTarget(
	ctx context.Context,
	server *gotmux.Server,
	id string, name string,
) (session.Session, error) {
	rows, err := session.ListLive(ctx, server, "")
	if err != nil {
		return session.Session{}, oops.In("cli").
			With("operation", "resolve_picker_session").
			Wrap(err)
	}

	for _, row := range rows {
		if (id == "" || row.ID == id) && row.Name == name {
			return clonePickerTarget(row), nil
		}
	}

	return session.Session{}, errPickerTargetChanged
}

func agentSummaries(observed []agents.AgentSession) []session.AgentSummary {
	type key struct {
		socket string
		id     string
		name   string
	}

	index := make(map[key]int)
	result := make([]session.AgentSummary, 0)

	for _, item := range observed {
		group := key{socket: item.ServerSocket, id: item.SessionID, name: item.SessionName}

		position, ok := index[group]
		if !ok {
			position = len(result)
			index[group] = position

			result = append(result, session.AgentSummary{
				TmuxServerSocket:  item.ServerSocket,
				TmuxSessionID:     item.SessionID,
				TmuxSessionName:   item.SessionName,
				Total:             0,
				Active:            0,
				Waiting:           0,
				Failed:            0,
				Interrupted:       0,
				Unknown:           0,
				IdleSince:         time.Time{},
				WaitingSince:      time.Time{},
				ActivityChangedAt: time.Time{},
				Agents:            nil,
			})
		}

		summary := &result[position]
		agent := agentSession(item)
		summary.Agents = append(summary.Agents, agent)
		summary.Total++
		summary.ActivityChangedAt = laterTime(summary.ActivityChangedAt, item.ActivityChanged)

		switch agent.Status {
		case session.AgentStatusRunning:
			summary.Active++
		case session.AgentStatusWaiting:
			summary.Waiting++
			summary.WaitingSince = earlierNonZero(summary.WaitingSince, agent.StatusSince)
		case session.AgentStatusFailed:
			summary.Failed++
		case session.AgentStatusInterrupted:
			summary.Interrupted++
			summary.IdleSince = earlierNonZero(summary.IdleSince, agent.StatusSince)
		case session.AgentStatusIdle:
			summary.IdleSince = earlierNonZero(summary.IdleSince, agent.StatusSince)
		case session.AgentStatusUnknown,
			session.AgentStatusSleeping,
			session.AgentStatusMerged,
			session.AgentStatusClosed:
			summary.Unknown++
		}
	}

	return result
}

func agentSession(item agents.AgentSession) session.AgentSession {
	detail := session.AgentSession{
		PositionKnown:    false,
		WindowIndex:      0,
		PaneLeft:         0,
		PaneTop:          0,
		RegistryID:       item.ID,
		Harness:          item.Harness,
		HarnessSession:   item.HarnessSessionID,
		SessionID:        item.HarnessSessionID,
		Host:             "",
		PaneID:           item.PaneID,
		PanePID:          item.PanePID,
		CWD:              item.CWD,
		ProjectRoot:      item.ProjectRoot,
		GitBranch:        "",
		Worktree:         "",
		GitRepo:          "",
		GitHasRemote:     false,
		GitChanges:       "",
		LinkedWorktree:   false,
		GitAhead:         0,
		GitBehind:        0,
		GitTrackingKnown: false,
		GitStash:         0,
		GitConflicts:     0,
		GitDirty:         false,
		GitUnmerged:      0,
		SessionPath:      item.SessionPath,
		Executable:       item.Command,
		PID:              item.PanePID,
		Status:           agentStatus(item),
		InitialIdle:      item.InitialIdle,
		StatusSince:      item.ActivityChanged,
		Model:            item.Model,
		WaitingReason:    item.WaitingReason,
		FailureReason:    item.FailureReason,
		Detail:           item.Detail,
		LastTool:         item.LastTool,
		Task:             "",
		PromptAt:         item.PromptAt,
	}
	detail.HarnessSession = harnessSessionLabel(detail)

	return detail
}

func agentStatus(item agents.AgentSession) session.AgentStatus {
	switch item.Attention {
	case string(agents.StateWaiting):
		return session.AgentStatusWaiting
	case string(agents.StateFailed):
		return session.AgentStatusFailed
	case "idle":
		if item.Activity == string(aht.ActivityInterrupted) {
			return session.AgentStatusInterrupted
		}

		return session.AgentStatusIdle
	}

	switch item.Activity {
	case string(aht.ActivityRunning):
		return session.AgentStatusRunning
	case string(aht.ActivityInterrupted):
		return session.AgentStatusInterrupted
	case string(aht.ActivityIdle):
		return session.AgentStatusIdle
	case string(aht.ActivityWaiting):
		return session.AgentStatusWaiting
	case string(aht.ActivityFailed):
		return session.AgentStatusFailed
	default:
		return session.AgentStatusUnknown
	}
}

func laterTime(left time.Time, right time.Time) time.Time {
	if right.After(left) {
		return right
	}

	return left
}

func earlierNonZero(left time.Time, right time.Time) time.Time {
	if left.IsZero() || (!right.IsZero() && right.Before(left)) {
		return right
	}

	return left
}

func clonePickerTarget(target session.Session) session.Session {
	target.NameRaw = slices.Clone(target.NameRaw)
	target.PathRaw = slices.Clone(target.PathRaw)
	target.Agents = slices.Clone(target.Agents)

	return target
}

func (s *services) startInitialReads(ctx context.Context) {
	agentStore := s.agentStore
	if s.daemonCache != nil {
		if _, ok := s.daemonCache.cachedAgents(); ok {
			agentStore = nil
		}
	}

	s.initialReads = openInitialReads(ctx, s.server, agentStore)
}

func (s *services) loadTasksFromInitialReads(ctx context.Context) ([]task.Live, bool, error) {
	if s.initialReads == nil {
		return nil, false, nil
	}

	res, ok, readErr := s.initialReads.tmuxSnapshot(ctx)
	if !ok {
		if readErr != nil {
			return nil, true, oops.In("cli").With("operation", "load_tasks").Wrap(readErr)
		}

		return nil, false, nil
	}

	if readErr != nil && !errors.Is(readErr, gotmux.ErrNoServer) {
		return nil, true, oops.In("cli").With("operation", "load_tasks").Wrap(readErr)
	}

	var panes []gotmux.PaneInfo
	if readErr == nil {
		panes = res.Panes
	}

	live, err := task.InventoryFromPanes(ctx, panes, task.NewStore(s.workspace.Tasks))
	if err != nil {
		return nil, true, oops.In("cli").With("operation", "load_tasks").Wrap(err)
	}

	return live, true, nil
}

func (s *services) listCatalog(
	ctx context.Context,
	saved session.SavedSnapshots,
) (session.CatalogResult, error) {
	opts := session.CatalogOptions{
		Server:           s.server,
		Repository:       saved,
		RepositorySource: s.workspace.Repository,
		GenerationID:     "",
		CurrentPane:      s.currentPane,
		CurrentSessionID: s.currentSessionID,
		LiveRead:         nil,
	}

	if s.initialReads != nil {
		res, ok, readErr := s.initialReads.tmuxSnapshot(ctx)
		if ok {
			opts.LiveRead = &session.LiveRead{Result: res, Err: readErr}
		} else if readErr != nil {
			return session.CatalogResult{
				Sessions: nil,
				Status:   session.StatusFailed,
				LiveErr:  readErr,
				SavedErr: nil,
			}, oops.In("cli").With("operation", "load_picker_catalog").Wrap(readErr)
		}
	}

	result, err := session.ListCatalog(ctx, opts)
	if err != nil {
		// Partial results keep live sessions visible when the saved repository cannot be read.
		return result, oops.In("cli").With("operation", "load_picker_catalog").Wrap(err)
	}

	return result, nil
}

func (s *services) activatePane(
	ctx context.Context,
	target session.Session,
	paneID string, clientName string,
) error {
	if err := revalidatePickerLiveTarget(ctx, s.server, target); err != nil {
		return err
	}

	current := agents.CurrentTarget{PaneID: "", Client: clientName, SessionID: "", Session: ""}
	if clientName == "" {
		current.PaneID = s.currentPane
		if current.PaneID == "" {
			current.PaneID = s.tmuxVars.TMUXPane
		}
	}

	navigator, err := agents.NewNavigator(agents.NavigatorOptions{
		Server:     s.server,
		StatePath:  "",
		Target:     current,
		Controller: nil,
		Source:     s.agentStore,
	})
	if err != nil {
		return oops.In("cli").With("operation", "construct_picker_navigator").Wrap(err)
	}

	_, err = navigator.Focus(
		ctx,
		agents.FocusTarget{PaneID: paneID, SessionID: target.ID, SessionName: target.Name},
	)
	if err != nil {
		return oops.In("cli").With("operation", "focus_picker_pane").Wrap(err)
	}

	return nil
}

func (s *services) observePaneLocations(ctx context.Context) ([]tui.PaneLocation, error) {
	var (
		panes []agents.PaneLocation
		err   error
	)

	if s.initialReads != nil {
		res, ok, readErr := s.initialReads.tmuxSnapshot(ctx)
		if ok {
			if readErr != nil {
				return nil, oops.In("cli").With("operation", "observe_picker_panes").Wrap(readErr)
			}

			panes = make([]agents.PaneLocation, 0, len(res.Panes))
			for _, pane := range res.Panes {
				panes = append(panes, agents.PaneLocationFromInfo(pane))
			}

			s.daemonCache.seedPanes(panes)
		} else if readErr != nil {
			return nil, oops.In("cli").With("operation", "observe_picker_panes").Wrap(readErr)
		}
	}

	if panes == nil {
		if s.daemonCache != nil {
			panes, err = s.daemonCache.observePanes(ctx, s.server)
		} else {
			panes, err = agents.ObservePanes(ctx, s.server)
		}

		if err != nil {
			return nil, oops.In("cli").With("operation", "observe_picker_panes").Wrap(err)
		}
	}

	result := make([]tui.PaneLocation, 0, len(panes))
	for _, pane := range panes {
		result = append(result, tui.PaneLocation{
			ServerSocket: pane.ServerSocket,
			SessionID:    pane.SessionID,
			SessionName:  pane.SessionName,
			WindowID:     pane.WindowID,
			WindowIndex:  pane.WindowIndex,
			PaneID:       pane.PaneID,
			PaneIndex:    pane.PaneIndex,
			PanePID:      pane.PanePID,
			Command:      pane.Command,
			PaneLeft:     strconv.Itoa(pane.Left),
			PaneTop:      strconv.Itoa(pane.Top),
		})
	}

	return result, nil
}

func (s *services) agentSnapshot(
	ctx context.Context,
	observed []agents.AgentSession,
) tui.AgentSnapshot {
	var (
		panes    []tui.PaneLocation
		panesErr error
		timing   tui.AgentLoadTiming
		observer sync.WaitGroup
	)

	if len(observed) > 0 {
		observer.Go(func() {
			paneCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()

			started := time.Now()
			panes, panesErr = s.TmuxPaneLocations(paneCtx)
			timing.Panes = time.Since(started)
		})
	}

	summaries := agentSummaries(observed)

	namesCache := &s.sessionNames
	if s.sharedNames != nil {
		namesCache = s.sharedNames
	}

	titlesCache := &s.titles
	if s.sharedTitles != nil {
		titlesCache = s.sharedTitles
	}

	namesStarted := time.Now()

	namesCache.annotateInventory(ctx, summaries)

	timing.Names = time.Since(namesStarted)
	titlesStarted := time.Now()

	if s.daemonCache != nil {
		titlesCache.applyCached(observed, summaries)
	} else {
		titlesCache.annotate(ctx, observed, summaries)
	}

	timing.Titles = time.Since(titlesStarted)

	observer.Wait()

	if len(observed) > 0 {
		s.recordPaneOutcome(ctx, panesErr)
	}

	return tui.AgentSnapshot{
		Summaries:     summaries,
		Panes:         panes,
		PanesObserved: len(observed) > 0 && panesErr == nil,
		Timing:        timing,
	}
}

func (s *services) recordPaneOutcome(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}

	s.panesEpisodeMu.Lock()
	changed := s.panesEpisode.Observe(err)
	s.panesEpisodeMu.Unlock()

	if !changed {
		return
	}

	if err == nil {
		zerolog.Ctx(ctx).Info().Str("component", "picker").Str("operation", "observe_picker_panes").
			Str("status", "recovered").
			Msg("agent pane locations are observed again")

		return
	}

	zerolog.Ctx(ctx).Warn().Str("component", "picker").Str("operation", "observe_picker_panes").
		Str("status", "degraded").
		Str("reason", "observe_failed").Func(logging.Cause(err)).
		Msg("agent pane locations were not observed")
}

func (s *services) takeDeferredAgentViews() []tui.AgentView {
	s.viewsMu.Lock()
	defer s.viewsMu.Unlock()

	views := s.deferredViews
	s.deferredViews = nil

	return views
}

func (s *services) performDeferredSwitch(
	ctx context.Context,
	target session.Session,
	paneID string,
) error {
	return s.performSwitch(ctx, target, paneID, "", "")
}

func (s *services) performSwitch(
	ctx context.Context,
	target session.Session,
	paneID string, clientName string, originSessionID string,
) error {
	target = clonePickerTarget(target)
	if err := revalidatePickerLiveTarget(ctx, s.server, target); err != nil {
		return err
	}

	return s.performSwitchValidated(ctx, target, paneID, clientName, originSessionID, nil)
}

func (s *services) performPopupSwitch(
	ctx context.Context,
	target session.Session,
	paneID string,
	clientName string,
	originSessionID string,
	views []tui.AgentView,
	heights []session.PopupHeight,
) (gotmux.ClientInfo, bool, error, error) {
	if clientName == "" || originSessionID == "" {
		closeErr := closePopupByName(ctx, s.server, clientName)
		enterErr := s.performSwitchValidated(
			ctx,
			target,
			paneID,
			clientName,
			originSessionID,
			views,
		)
		s.recordPopupHeights(ctx, heights)

		return gotmux.ClientInfo{}, false, closeErr, enterErr
	}

	var (
		navLock    *agents.NavigationLock
		navLockErr error
	)
	if paneID != "" {
		navLock, navLockErr = s.acquireAgentNavigationLock(ctx, clientName)
	}

	res, err := s.workflow.SwitchPopupClient(ctx, session.PopupSwitchRequest{
		Target:          target,
		ClientName:      clientName,
		OriginSessionID: originSessionID,
		PaneID:          paneID,
	})

	var closeErr error
	if !res.PopupClosed {
		closeErr = closePopupByName(ctx, s.server, clientName)
	}

	haveClient := res.Client.Name != ""

	if err != nil {
		releaseErr := navLock.Release(ctx)
		switchErr := oops.In("cli").With("operation", "switch_picker_session").Wrap(err)

		switchedName := ""
		if res.Outcome.Started {
			switchedName = res.Outcome.SessionName
		}

		return res.Client, haveClient, closeErr, errors.Join(
			switchErr,
			navLockErr,
			releaseErr,
			s.recordPickerState(ctx, switchedName, views, heights),
		)
	}

	viewPaneID := paneID
	if viewPaneID == "" {
		viewPaneID = target.ActivePaneID
	}

	if viewPaneID != "" {
		views = append(views, tui.AgentView{Session: target.SemanticIdentity(), PaneID: viewPaneID})
	}

	var focusErr error
	if paneID != "" {
		focusErr = s.recordFocusedAgentPaneLocked(ctx, navLock, navLockErr, target, paneID, res)
	} else {
		focusErr = errors.Join(navLockErr, navLock.Release(ctx))
	}

	// History fsyncs once, after the popup is closed and the target session/pane is focused.
	return res.Client, haveClient, closeErr, errors.Join(
		focusErr,
		s.recordPickerState(ctx, res.Outcome.SessionName, views, heights),
	)
}

func (s *services) acquireAgentNavigationLock(
	ctx context.Context,
	clientName string,
) (*agents.NavigationLock, error) {
	navigator, err := s.newPickerNavigator(clientName)
	if err != nil {
		return nil, err
	}

	lock, err := navigator.AcquireNavigationLock(ctx)
	if err != nil {
		return nil, oops.In("cli").With("operation", "focus_picker_pane").Wrap(err)
	}

	return lock, nil
}

func (s *services) newPickerNavigator(clientName string) (*agents.Navigator, error) {
	navigator, err := agents.NewNavigator(agents.NavigatorOptions{
		Server:    s.server,
		StatePath: "",
		Target: agents.CurrentTarget{
			PaneID:    "",
			Client:    clientName,
			SessionID: "",
			Session:   "",
		},
		Controller: nil,
		Source:     s.agentStore,
	})
	if err != nil {
		return nil, oops.In("cli").With("operation", "construct_picker_navigator").Wrap(err)
	}

	return navigator, nil
}

func (s *services) recordFocusedAgentPaneLocked(
	ctx context.Context,
	navLock *agents.NavigationLock,
	navLockErr error,
	target session.Session,
	paneID string,
	res session.PopupSwitchResult,
) (retErr error) {
	defer func() {
		if navLock != nil {
			retErr = errors.Join(retErr, navLock.Release(ctx))
		}
	}()

	if res.TargetPane == nil {
		return errors.Join(
			navLockErr,
			oops.In("cli").With("operation", "focus_picker_pane").Wrap(agents.ErrPaneNotLive),
		)
	}

	if navLock == nil {
		if navLockErr != nil {
			return navLockErr
		}

		return nil
	}

	targetLoc := agents.PaneLocationFromInfo(*res.TargetPane)

	if res.PreviousPane == nil {
		if releaseErr := navLock.Release(ctx); releaseErr != nil {
			return releaseErr
		}

		navigator, err := s.newPickerNavigator(res.Outcome.Client)
		if err != nil {
			return err
		}

		_, focusErr := navigator.Focus(
			ctx,
			agents.FocusTarget{PaneID: paneID, SessionID: target.ID, SessionName: target.Name},
		)
		if focusErr != nil {
			return oops.In("cli").With("operation", "focus_picker_pane").Wrap(focusErr)
		}

		return nil
	}

	prevLoc := agents.PaneLocationFromInfo(*res.PreviousPane)
	currentCtx := agents.CurrentContext{
		ServerSocket: prevLoc.ServerSocket,
		ClientName:   res.Outcome.Client,
		ClientTTY:    res.Client.TTY,
		SessionID:    prevLoc.SessionID,
		SessionName:  prevLoc.SessionName,
		WindowID:     prevLoc.WindowID,
		PaneID:       prevLoc.PaneID,
		PanePID:      prevLoc.PanePID,
		ServerPID:    res.ServerPID,
	}

	if err := navLock.RecordFocusedAgent(ctx, currentCtx, targetLoc); err != nil {
		return oops.In("cli").With("operation", "focus_picker_pane").Wrap(err)
	}

	return nil
}

func (s *services) recordPickerState(
	ctx context.Context,
	switched string,
	views []tui.AgentView,
	heights []session.PopupHeight,
) error {
	identity, recordSwitch := s.workflow.SwitchHistoryIdentity(switched)
	if s.workspace.History == "" || (!recordSwitch && len(views) == 0 && len(heights) == 0) {
		return nil
	}

	_, err := session.UpdateState(ctx, s.workspace.History, func(st *session.State) {
		if recordSwitch {
			st.RecordSwitch(identity)
		}

		for _, view := range views {
			st.RecordAgentView(view.Session, view.PaneID)
		}

		for _, fit := range heights {
			st.SetPopupHeight(fit.Mode, fit.Height)
		}
	})
	if err != nil {
		return oops.In("cli").
			Code("history_failed").
			With("operation", "record_picker_history").
			Wrap(err)
	}

	return nil
}

func (s *services) performSwitchValidated(
	ctx context.Context,
	target session.Session,
	paneID string, clientName string, originSessionID string,
	views []tui.AgentView,
) error {
	var outcome session.EnterOutcome

	var err error
	if clientName != "" && originSessionID != "" {
		outcome, err = s.workflow.SwitchSessionOutcomeForClientTarget(
			ctx,
			target,
			clientName,
			originSessionID,
		)
	} else {
		outcome, err = s.workflow.SwitchSessionOutcome(ctx, target.Name)
	}

	if err != nil {
		switchErr := oops.In("cli").With("operation", "switch_picker_session").Wrap(err)

		return errors.Join(switchErr, s.recordPickerHistory(ctx, "", views))
	}

	viewPaneID := paneID
	if viewPaneID == "" {
		viewPaneID = target.ActivePaneID
	}

	if viewPaneID != "" {
		views = append(views, tui.AgentView{Session: target.SemanticIdentity(), PaneID: viewPaneID})
	}

	var activateErr error
	if paneID != "" {
		activateErr = s.activatePane(ctx, target, paneID, outcome.Client)
	}

	// History fsyncs, so it is recorded once, after the switch and pane focus.
	return errors.Join(activateErr, s.recordPickerHistory(ctx, outcome.SessionName, views))
}

func (s *services) recordPickerHistory(
	ctx context.Context,
	switched string,
	views []tui.AgentView,
) error {
	identity, recordSwitch := s.workflow.SwitchHistoryIdentity(switched)
	if s.workspace.History == "" || (!recordSwitch && len(views) == 0) {
		return nil
	}

	_, err := session.UpdateState(ctx, s.workspace.History, func(st *session.State) {
		if recordSwitch {
			st.RecordSwitch(identity)
		}

		for _, view := range views {
			st.RecordAgentView(view.Session, view.PaneID)
		}
	})
	if err != nil {
		return oops.In("cli").
			Code("history_failed").
			With("operation", "record_picker_history").
			Wrap(err)
	}

	return nil
}

func (s *services) remoteConnection(id string) (config.RemoteConnectionConfig, bool) {
	for _, connection := range s.workspace.Config.Remote.Connections {
		if connection.ID == id {
			return connection, true
		}
	}

	var empty config.RemoteConnectionConfig

	return empty, false
}

func (s *services) performDeferredAttach(ctx context.Context, target session.Session) error {
	target = clonePickerTarget(target)
	if err := revalidatePickerLiveTarget(ctx, s.server, target); err != nil {
		return err
	}

	_, err := s.workflow.AttachSession(ctx, target.Name)
	if err != nil {
		return oops.In("cli").With("operation", "attach_picker_session").Wrap(err)
	}

	if target.ActivePaneID != "" && s.workspace.History != "" {
		_, err := session.UpdateState(ctx, s.workspace.History, func(st *session.State) {
			st.RecordAgentView(target.SemanticIdentity(), target.ActivePaneID)
		})
		if err != nil {
			zerolog.Ctx(ctx).Warn().Str("component", "agents").Str("operation", "record_view").
				Str("status", "degraded").
				Str("reason", "history_update_failed").Func(logging.Cause(err)).
				Msg("agent navigation history was not recorded")
		}
	}

	return nil
}

func (s *services) recordPopupHeights(ctx context.Context, heights []session.PopupHeight) {
	if s.workspace.History == "" || len(heights) == 0 {
		return
	}

	_, err := session.UpdateState(ctx, s.workspace.History, func(st *session.State) {
		for _, fit := range heights {
			st.SetPopupHeight(fit.Mode, fit.Height)
		}
	})
	if err != nil {
		zerolog.Ctx(ctx).Warn().Str("component", "picker").Str("operation", "record_popup_heights").
			Str("status", "degraded").
			Str("reason", "history_update_failed").Func(logging.Cause(err)).
			Msg("popup heights were not recorded")
	}
}

func (s *services) detachInvokingClient(ctx context.Context) error {
	client, err := invokingPickerClientWith(ctx, s.server, s.clientName, s.tmuxVars)
	if err != nil {
		return oops.In("cli").With("operation", "resolve_picker_client").Wrap(err)
	}

	if err := client.Handle().Detach(ctx); err != nil {
		return oops.In("cli").With("operation", "detach_picker_client").Wrap(err)
	}

	return nil
}

func (s *services) withInvokingClient(ctx context.Context) context.Context {
	return WithInvokingClient(ctx, s.clientName, s.tmuxVars)
}

func (s *services) originBridge() tui.OriginBridgeService {
	if s.remote.OriginBridge == nil {
		return nil
	}

	return invokingOriginBridge{parent: s, inner: s.remote.OriginBridge}
}

func (s *services) bindOriginActions() {
	if s.remote.Origin != nil {
		s.actions.Origin = invokingOriginDispatcher{parent: s, inner: s.remote.Origin}
	}
}
