package tui

import (
	"context"
	"errors"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/inbox"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/work"
)

var errIncompleteServices = errors.New("incomplete TUI services")

// Services are the picker's dependencies, grouped by concept. Sessions and History are required;
// a nil optional group disables its feature as its field describes.
type Services struct {
	Sessions SessionService
	History  HistoryStore
	// Actions runs row and menu actions, including those on remote and origin rows. Nil makes
	// every action fail as unavailable.
	Actions action.Dispatcher
	// Agents adds agent rows, counts and inbox evidence. Nil shows sessions without agents and
	// reads no evidence.
	Agents AgentService
	// Tasks, Work and Inbox feed the inbox view; a nil one leaves its part empty. With Inbox nil,
	// snooze and seen marks fail as unavailable.
	Tasks TaskSource
	Work  WorkSource
	Inbox InboxStore
	// Remote adds sessions on remote hosts when remote access is enabled. Nil also refuses to
	// enter remote rows or open remote evidence files; remote evidence URLs still open locally.
	Remote RemoteService
	// Origin adds the origin host's sessions when this picker runs behind a reverse bridge. Nil
	// lists none.
	Origin OriginService
}

// SessionService lists and enters sessions on the tmux server the picker runs against.
type SessionService interface {
	// LoadCatalog lists live and saved sessions. A partial listing comes with its error.
	LoadCatalog(ctx context.Context) (session.CatalogResult, error)
	// FinishFirstLoad is called once the picker's first load has returned, after which every
	// load must observe current state rather than reads started with the picker.
	FinishFirstLoad()
	// PrepareEntry checks that target can still be entered and returns the exit that enters it:
	// SwitchSession inside tmux, AttachLocal outside. Nothing changes until the host runs it.
	PrepareEntry(ctx context.Context, target session.Session) (Result, error)
	// ActivatePane switches to target and focuses paneID immediately.
	ActivatePane(ctx context.Context, target session.Session, paneID string) error
	PaneLocations(ctx context.Context) ([]PaneLocation, error)
	// InsideTmux reports whether the picker runs in a tmux client.
	InsideTmux() bool
	// WorkingDirectory is where a new session starts unless the user picks another directory.
	WorkingDirectory() (string, error)
}

// HistoryStore persists the picker history: recent switches, agent views and session keys.
type HistoryStore interface {
	Update(ctx context.Context, update session.StateUpdate) error
	// RecordAgentViews takes the agent panes the picker showed. It runs on the UI goroutine, so it
	// must not block: it returns the write for the picker to run in the background, or nil when
	// the store keeps the views and its owner writes them after the picker exits.
	RecordAgentViews(views []AgentView) func(context.Context) error
}

type AgentView struct {
	Session session.HistoryIdentity
	PaneID  string
}

// AgentService observes the coding agents running in tmux panes.
type AgentService interface {
	LoadSummaries(ctx context.Context) (AgentSnapshot, error)
	// WatchSummaries publishes snapshots as the source observes them until ctx ends or publish
	// fails. Changes between two snapshots may be coalesced, and a publish may carry an error.
	WatchSummaries(
		ctx context.Context,
		publish func(revision uint64, snapshot AgentSnapshot, err error) error,
	) error
	// LastReport returns the last assistant message of the agent's conversation, or "" before
	// it has one.
	LastReport(ctx context.Context, agent session.AgentSession) (string, error)
}

type AgentSnapshot struct {
	Summaries     []session.AgentSummary
	Panes         []PaneLocation
	PanesObserved bool
	Timing        AgentLoadTiming
}

type AgentLoadTiming struct {
	List   time.Duration
	Names  time.Duration
	Titles time.Duration
	Panes  time.Duration
}

type TaskSource interface {
	LoadTasks(ctx context.Context) ([]task.Live, error)
	SyncTasks(ctx context.Context, titles map[string]string) (bool, error)
}

type WorkSource interface {
	LoadWork(ctx context.Context) ([]work.Item, error)
	SyncWork(ctx context.Context) (bool, error)
}

type InboxStore interface {
	LoadInbox(ctx context.Context) (inbox.State, error)
	UpdateInbox(ctx context.Context, change func(*inbox.State) error) (inbox.State, error)
}

// RemoteService serves sessions on the configured remote hosts, identified by connection ID.
type RemoteService interface {
	LoadCatalog() (RemoteCatalog, error)
	// WatchCatalog publishes catalogs as the source observes them until ctx ends. Changes between
	// two catalogs may be coalesced, and a publish may carry an error.
	WatchCatalog(ctx context.Context, publish func(RemoteCatalog, error)) error
	// Attach builds the terminal attach to target, focusing paneID when set. The host runs it
	// for an AttachRemote result once the picker has released the terminal.
	Attach(ctx context.Context, target session.Session, paneID string) (tea.ExecCommand, error)
	// Open opens target, a path on the connection's host, with that host's opener. An unknown
	// connection fails with the adapter's connection-changed error.
	Open(ctx context.Context, connectionID string, target string) error
}

// OriginService lists the sessions of the origin host that opened this picker through the
// reverse bridge. A picker with no bridge client lists none.
type OriginService interface {
	LoadSessions(ctx context.Context) ([]session.Session, error)
}

func validateServices(services Services) error {
	if services.Sessions == nil || services.History == nil {
		return errIncompleteServices
	}

	return nil
}
