//go:build linux || darwin

package picker

import (
	"context"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/zigai/aht/v2/pkg/aht"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/inbox"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/work"
)

const (
	daemonAgentWatchRetry  = 2 * time.Second
	daemonWorkSyncCooldown = 5 * time.Minute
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
	_, _ = c.loadHistory()
	_, _ = c.loadWork(ctx)
	_, _ = c.loadInbox(ctx)

	if c.agentStore != nil {
		if observed, err := agents.LoadLiveAgents(ctx, c.agentStore); err == nil {
			c.setAgents(observed)
		}
	}
}

func (c *daemonCache) watchAgents(ctx context.Context) {
	if c.agentStore == nil {
		return
	}

	var filter aht.Filter

	for ctx.Err() == nil {
		err := c.agentStore.Watch(ctx, filter, func(snapshot aht.StateSnapshot) error {
			observed := agents.ObservedAgentSessions(snapshot.Sessions)
			c.setAgentsWithRev(snapshot.Revision, observed)

			return nil
		})
		if ctx.Err() != nil {
			return
		}

		if err != nil {
			c.clearAgentsLoaded()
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
	cloned := slices.Clone(observed)

	c.agentsMu.Lock()

	c.liveAgents = cloned
	if revision > 0 {
		c.liveRev = revision
	} else {
		c.liveRev++
		revision = c.liveRev
	}

	c.agentsLoaded = true
	c.agentsMu.Unlock()

	c.broadcastAgents(agentWatchEvent{revision: revision, observed: cloned})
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

	if c.agentsLoaded {
		ch <- agentWatchEvent{revision: c.liveRev, observed: slices.Clone(c.liveAgents)}
	}

	c.agentsMu.RUnlock()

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

func (c *daemonCache) loadConfig() (*config.Config, error) {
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

	loaded, err := session.LoadState(c.workspace.History)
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
