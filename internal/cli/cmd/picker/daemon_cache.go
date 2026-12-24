//go:build linux || darwin

package picker

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/zigai/aht/v2/pkg/aht"
	gotmux "github.com/zigai/gotmux/tmux"
	"golang.org/x/sync/singleflight"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/inbox"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/tui"
	"github.com/zigai/sesh/internal/work"
)

const (
	daemonAgentWatchRetry  = 2 * time.Second
	daemonWorkSyncCooldown = 5 * time.Minute
	daemonGitCacheTTL      = 9 * time.Second
	daemonGHCacheTTL       = time.Minute
	daemonGHFailureTTL     = 30 * time.Second
	daemonPaneCacheTTL     = 1500 * time.Millisecond
)

type agentWatchEvent struct {
	revision uint64
	observed []agents.AgentSession
}

type daemonCache struct {
	workspace  app.Workspace
	configPath string
	noConfig   bool
	agentStore agents.SnapshotSource

	//exhaustruct:optional
	cfgMu    sync.Mutex
	cfg      *config.Config
	cfgStamp sessionNameStamp
	cfgHas   bool
	cfgGen   uint64

	//exhaustruct:optional
	stateMu    sync.Mutex
	state      *session.State
	stateStamp sessionNameStamp
	stateHas   bool

	//exhaustruct:optional
	workMu    sync.Mutex
	workItems []work.Item
	workStamp sessionNameStamp
	workHas   bool

	//exhaustruct:optional
	workSyncMu   sync.Mutex
	lastWorkSync time.Time
	//exhaustruct:optional
	prLookups work.PRLookupLog

	//exhaustruct:optional
	inboxMu    sync.Mutex
	inboxState inbox.State
	inboxStamp sessionNameStamp
	inboxHas   bool

	//exhaustruct:optional
	agentsMu     sync.RWMutex
	liveAgents   []agents.AgentSession
	liveRev      uint64
	agentsLoaded bool

	//exhaustruct:optional
	agentSubMu   sync.Mutex
	agentSubs    map[uint64]chan agentWatchEvent
	nextAgentSub uint64

	sessionNames transcriptNameCache
	titles       titleCache
	titleRefresh chan struct{}
	gitCache     *tui.GitMetadataCache
	ghCache      *tui.GHMetadataCache

	//exhaustruct:optional
	panesMu    sync.RWMutex
	panes      []agents.PaneLocation
	panesAt    time.Time
	panesGroup singleflight.Group
}

func newDaemonCache(
	workspace app.Workspace,
	configPath string,
	noConfig bool,
	agentStore agents.SnapshotSource,
) *daemonCache {
	emptyStamp := sessionNameStamp{Inode: 0, Size: 0, Modified: 0}
	cache := &daemonCache{
		workspace:    workspace,
		configPath:   configPath,
		noConfig:     noConfig,
		agentStore:   agentStore,
		cfg:          workspace.Config.Clone(),
		cfgStamp:     emptyStamp,
		cfgHas:       false,
		cfgGen:       1,
		state:        nil,
		stateStamp:   emptyStamp,
		stateHas:     false,
		workItems:    nil,
		workStamp:    emptyStamp,
		workHas:      false,
		lastWorkSync: time.Time{},
		inboxState:   inbox.State{Version: 0, Snoozes: nil, Unseen: nil},
		inboxStamp:   emptyStamp,
		inboxHas:     false,
		liveAgents:   nil,
		liveRev:      0,
		agentsLoaded: false,
		agentSubs:    make(map[uint64]chan agentWatchEvent),
		nextAgentSub: 0,
		sessionNames: transcriptNameCache{restored: false, cache: nil},
		titles:       titleCache{restored: false, cache: nil, inflight: singleflightGroup()},
		titleRefresh: make(chan struct{}, 1),
		gitCache:     tui.NewGitMetadataCache(daemonGitCacheTTL),
		ghCache:      tui.NewGHMetadataCache(daemonGHCacheTTL, daemonGHFailureTTL),
		panes:        nil,
		panesAt:      time.Time{},
		panesGroup:   singleflightGroup(),
	}

	if path := cache.effectiveConfigPath(); path != "" {
		if stamp, ok := fileStamp(path); ok {
			cache.cfgStamp = stamp
			cache.cfgHas = true
		}
	}

	return cache
}

func (c *daemonCache) warm(ctx context.Context) {
	_, err := c.loadHistory()
	logWarmFailure(ctx, "history", err)

	_, err = c.loadWork(ctx)
	logWarmFailure(ctx, "work", err)

	_, err = c.loadInbox(ctx)
	logWarmFailure(ctx, "inbox", err)

	c.titles.restore()

	if c.agentStore != nil {
		observed, err := agents.LoadLiveAgents(ctx, c.agentStore)
		if err != nil {
			logWarmFailure(ctx, "agents", err)
		} else {
			c.setAgents(observed)
		}
	}
}

func (c *daemonCache) runTitleRefresher(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.titleRefresh:
		}

		observed, ok := c.cachedAgents()
		if !ok || len(observed) == 0 {
			continue
		}

		if c.titles.refresh(ctx, observed) {
			c.broadcastCurrentAgents()
		}
	}
}

func (c *daemonCache) requestTitleRefresh() {
	if c == nil || c.titleRefresh == nil {
		return
	}

	select {
	case c.titleRefresh <- struct{}{}:
	default:
	}
}

func (c *daemonCache) broadcastCurrentAgents() {
	c.agentsMu.Lock()
	if !c.agentsLoaded {
		c.agentsMu.Unlock()

		return
	}

	c.liveRev++
	event := agentWatchEvent{revision: c.liveRev, observed: c.liveAgents}
	c.agentsMu.Unlock()

	c.broadcastAgents(event)
}

func (c *daemonCache) watchAgents(ctx context.Context) {
	if c.agentStore == nil {
		return
	}

	var (
		filter  aht.Filter
		episode logging.Episode
	)

	for ctx.Err() == nil {
		err := c.agentStore.Watch(ctx, filter, func(snapshot aht.StateSnapshot) error {
			if episode.Observe(nil) {
				zerolog.Ctx(ctx).Info().
					Str("component", "picker").
					Str("operation", "watch_agents").
					Str("status", "recovered").
					Msg("picker daemon agent watch recovered")
			}

			observed := agents.ObservedAgentSessions(snapshot.Sessions)
			c.setAgentsWithRev(snapshot.Revision, observed)

			return nil
		})
		if ctx.Err() != nil {
			return
		}

		if err != nil {
			c.clearAgentsLoaded()

			if episode.Observe(err) {
				zerolog.Ctx(ctx).Warn().
					Str("component", "picker").
					Str("operation", "watch_agents").
					Str("status", "degraded").
					Str("reason", "watch_failed").
					Func(logging.Cause(err)).
					Msg("picker daemon lost its agent watch; retrying")
			}
		}

		timer := time.NewTimer(daemonAgentWatchRetry)

		select {
		case <-ctx.Done():
			timer.Stop()

			return
		case <-timer.C:
		}
	}
}

func (c *daemonCache) setAgents(observed []agents.AgentSession) {
	c.setAgentsWithRev(0, observed)
}

func (c *daemonCache) setAgentsWithRev(revision uint64, observed []agents.AgentSession) {
	c.agentsMu.Lock()

	unchanged := c.agentsLoaded && slices.EqualFunc(c.liveAgents, observed, sameObservedAgent)
	if unchanged {
		c.agentsMu.Unlock()

		return
	}

	if revision > c.liveRev {
		c.liveRev = revision
	} else {
		c.liveRev++
	}

	nextRev := c.liveRev

	cloned := slices.Clone(observed)
	c.liveAgents = cloned
	c.agentsLoaded = true
	c.agentsMu.Unlock()

	c.requestTitleRefresh()
	c.broadcastAgents(agentWatchEvent{revision: nextRev, observed: cloned})
}

func sameObservedAgent(a agents.AgentSession, b agents.AgentSession) bool {
	return sameObservedAgentIdentity(a, b) &&
		sameObservedAgentLocation(a, b) &&
		sameObservedAgentState(a, b)
}

func sameObservedAgentIdentity(a agents.AgentSession, b agents.AgentSession) bool {
	return a.ID == b.ID &&
		a.Harness == b.Harness &&
		a.HarnessSessionID == b.HarnessSessionID &&
		a.SessionPath == b.SessionPath &&
		a.Command == b.Command &&
		a.Interactive == b.Interactive &&
		slices.Equal(a.ResumeCommand, b.ResumeCommand)
}

func sameObservedAgentLocation(a agents.AgentSession, b agents.AgentSession) bool {
	return a.ServerSocket == b.ServerSocket &&
		a.SessionID == b.SessionID &&
		a.SessionName == b.SessionName &&
		a.WindowID == b.WindowID &&
		a.WindowIndex == b.WindowIndex &&
		a.PaneID == b.PaneID &&
		a.PaneIndex == b.PaneIndex &&
		a.PanePID == b.PanePID &&
		a.CWD == b.CWD &&
		a.ProjectRoot == b.ProjectRoot
}

func sameObservedAgentState(a agents.AgentSession, b agents.AgentSession) bool {
	return a.Presence == b.Presence &&
		a.Activity == b.Activity &&
		a.InitialIdle == b.InitialIdle &&
		a.Attention == b.Attention &&
		a.ActivityChanged.Equal(b.ActivityChanged) &&
		a.Model == b.Model &&
		a.WaitingReason == b.WaitingReason &&
		a.FailureReason == b.FailureReason &&
		a.Detail == b.Detail &&
		a.LastTool == b.LastTool &&
		a.PromptAt.Equal(b.PromptAt)
}

func (c *daemonCache) seedPanes(panes []agents.PaneLocation) {
	if c == nil {
		return
	}

	c.panesMu.Lock()
	c.panes = slices.Clone(panes)
	c.panesAt = time.Now()
	c.panesMu.Unlock()
}

func (c *daemonCache) observePanes(
	ctx context.Context,
	server *gotmux.Server,
) ([]agents.PaneLocation, error) {
	c.panesMu.RLock()

	if !c.panesAt.IsZero() && time.Since(c.panesAt) < daemonPaneCacheTTL {
		cached := slices.Clone(c.panes)
		c.panesMu.RUnlock()

		return cached, nil
	}

	c.panesMu.RUnlock()

	value, err, _ := c.panesGroup.Do("panes", func() (any, error) {
		observeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()

		panes, observeErr := agents.ReadPanes(observeCtx, server)
		if observeErr != nil {
			return nil, observeErr
		}

		c.seedPanes(panes)

		return panes, nil
	})
	if err != nil {
		return nil, err
	}

	panes, _ := value.([]agents.PaneLocation)

	return slices.Clone(panes), nil
}

func (c *daemonCache) broadcastAgents(event agentWatchEvent) {
	c.agentSubMu.Lock()
	defer c.agentSubMu.Unlock()

	for _, ch := range c.agentSubs {
		select {
		case <-ch:
		default:
		}

		select {
		case ch <- event:
		default:
		}
	}
}

func (c *daemonCache) subscribeAgents() (<-chan agentWatchEvent, func()) {
	ch := make(chan agentWatchEvent, 1)

	c.agentSubMu.Lock()
	c.nextAgentSub++
	id := c.nextAgentSub
	c.agentSubs[id] = ch
	c.agentSubMu.Unlock()

	c.agentsMu.RLock()
	loaded := c.agentsLoaded
	rev := c.liveRev

	var observed []agents.AgentSession
	if loaded {
		observed = slices.Clone(c.liveAgents)
	}

	c.agentsMu.RUnlock()

	if loaded {
		select {
		case ch <- agentWatchEvent{revision: rev, observed: observed}:
		default:
		}
	}

	unsubscribe := func() {
		c.agentSubMu.Lock()
		delete(c.agentSubs, id)
		c.agentSubMu.Unlock()
	}

	return ch, unsubscribe
}

func (c *daemonCache) shouldSyncWork(now time.Time) bool {
	c.workSyncMu.Lock()
	defer c.workSyncMu.Unlock()

	if !c.lastWorkSync.IsZero() && now.Sub(c.lastWorkSync) < daemonWorkSyncCooldown {
		return false
	}

	c.lastWorkSync = now

	return true
}

func (c *daemonCache) configGen() uint64 {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()

	return c.cfgGen
}

func (c *daemonCache) configSnapshot() (*config.Config, uint64) {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()

	return c.cfg.Clone(), c.cfgGen
}

func (c *daemonCache) clearAgentsLoaded() {
	c.agentsMu.Lock()
	c.agentsLoaded = false
	c.agentsMu.Unlock()
}

func (c *daemonCache) cachedAgents() ([]agents.AgentSession, bool) {
	c.agentsMu.RLock()
	defer c.agentsMu.RUnlock()

	if !c.agentsLoaded {
		return nil, false
	}

	return slices.Clone(c.liveAgents), true
}

func (c *daemonCache) loadConfig(ctx context.Context) (*config.Config, error) {
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()

	if c.noConfig {
		return c.cfg.Clone(), nil
	}

	path := c.effectiveConfigPath()
	stamp, exists := fileStamp(path)

	if c.cfg != nil && exists == c.cfgHas && (!exists || stamp == c.cfgStamp) {
		return c.cfg.Clone(), nil
	}

	var opts []config.LoadOption
	if c.configPath != "" {
		opts = append(opts, config.WithExplicitPath(c.configPath))
	}

	loaded, err := config.Load(opts...)
	if err != nil {
		return nil, err
	}

	c.cfg = loaded
	c.cfgStamp = stamp
	c.cfgHas = exists
	c.cfgGen++

	if err := clibase.SetLogLevel(ctx, loaded.Settings.LogLevel); err != nil {
		zerolog.Ctx(ctx).Warn().
			Str("component", "picker").
			Str("operation", "reload_config").
			Str("status", "degraded").
			Str("reason", "log_level_update_failed").
			Func(logging.Cause(err)).
			Msg("picker daemon log level update failed")
	}

	return c.cfg.Clone(), nil
}

func (c *daemonCache) effectiveConfigPath() string {
	if c.noConfig {
		return ""
	}

	if c.configPath != "" {
		return c.configPath
	}

	if envPath := os.Getenv("SESH_CONFIG"); envPath != "" {
		return envPath
	}

	return config.DefaultConfigPath()
}

func (c *daemonCache) loadHistory() (*session.State, error) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	stamp, exists := fileStamp(c.workspace.History)
	if c.state != nil && exists == c.stateHas && (!exists || stamp == c.stateStamp) {
		return cloneSessionState(c.state), nil
	}

	loaded, err := session.NewHistoryStore(c.workspace.History).Load()
	if err != nil {
		return nil, err
	}

	c.state = loaded
	c.stateStamp = stamp
	c.stateHas = exists

	return cloneSessionState(loaded), nil
}

func (c *daemonCache) loadWork(ctx context.Context) ([]work.Item, error) {
	c.workMu.Lock()
	defer c.workMu.Unlock()

	stamp, exists := fileStamp(c.workspace.Work)
	if c.workHas && exists && stamp == c.workStamp {
		return slices.Clone(c.workItems), nil
	}

	loaded, err := work.NewStore(c.workspace.Work).Load(ctx)
	if err != nil {
		return nil, err
	}

	c.workItems = loaded.Items
	c.workStamp = stamp
	c.workHas = exists

	return slices.Clone(loaded.Items), nil
}

func (c *daemonCache) loadInbox(ctx context.Context) (inbox.State, error) {
	c.inboxMu.Lock()
	defer c.inboxMu.Unlock()

	stamp, exists := fileStamp(c.workspace.Inbox)
	if c.inboxHas && exists && stamp == c.inboxStamp {
		return cloneInboxState(c.inboxState), nil
	}

	loaded, err := inbox.NewStore(c.workspace.Inbox).Load(ctx)
	if err != nil {
		return loaded, err
	}

	c.inboxState = loaded
	c.inboxStamp = stamp
	c.inboxHas = exists

	return cloneInboxState(loaded), nil
}

func logWarmFailure(ctx context.Context, source string, err error) {
	if err == nil || ctx.Err() != nil || errors.Is(err, os.ErrNotExist) {
		return
	}

	zerolog.Ctx(ctx).Warn().
		Str("component", "picker").
		Str("operation", "warm_picker_cache").
		Str("status", "degraded").
		Str("reason", "load_failed").
		Str("source", source).
		Func(logging.Cause(err)).
		Msg("picker daemon cache was not warmed")
}

func fileStamp(path string) (sessionNameStamp, bool) {
	if path == "" {
		return sessionNameStamp{}, false
	}

	info, err := os.Stat(path)
	if err != nil {
		return sessionNameStamp{}, false
	}

	return newSessionNameStamp(info), true
}

func cloneSessionState(state *session.State) *session.State {
	if state == nil {
		return nil
	}

	cloned := *state
	cloned.SwitchHistory = slices.Clone(state.SwitchHistory)
	cloned.RemoteSwitchHistory = slices.Clone(state.RemoteSwitchHistory)
	cloned.AgentViewHistory = slices.Clone(state.AgentViewHistory)
	cloned.SessionKeys = slices.Clone(state.SessionKeys)
	cloned.PopupHeights = slices.Clone(state.PopupHeights)

	return &cloned
}

func cloneInboxState(state inbox.State) inbox.State {
	return inbox.State{
		Version: state.Version,
		Snoozes: slices.Clone(state.Snoozes),
		Unseen:  slices.Clone(state.Unseen),
	}
}
