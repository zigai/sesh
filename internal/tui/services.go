package tui

import (
	"context"
	"errors"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/inbox"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/work"
)

const (
	EnterCompleted EnterAction = iota
	EnterNeedsAttach
	EnterNeedsSwitch
)

var (
	errIncompleteServices = errors.New("incomplete TUI services")
	errEnterUnavailable   = errors.New(
		"enter session is unavailable: no session enterer configured",
	)
)

type EnterAction uint8

type EnterOutcome struct {
	SessionName string
	Action      EnterAction
	Restored    bool
	Target      session.Session
}

type CatalogSource interface {
	LoadCatalog(ctx context.Context) (session.CatalogResult, error)
}

type InitialLoadFinisher interface {
	FinishInitialLoad()
}

type TmuxDetector interface {
	TmuxIsInsideTmux() bool
}

type SessionEnterer interface {
	EnterSession(ctx context.Context, target session.Session) (EnterOutcome, error)
}

type PaneService interface {
	TmuxActivatePane(ctx context.Context, target session.Session, paneID string) error
	TmuxPaneLocations(ctx context.Context) ([]PaneLocation, error)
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

type AgentSource interface {
	LoadAgentSummaries(ctx context.Context) (AgentSnapshot, error)
}

type AgentWatcher interface {
	WatchAgentSummaries(
		ctx context.Context,
		publish func(revision uint64, snapshot AgentSnapshot, err error) error,
	) error
}

type RemoteCatalogSource interface {
	LoadRemoteCatalog() (RemoteCatalog, error)
}

type RemoteCatalogWatcher interface {
	WatchRemoteCatalog(ctx context.Context, publish func(RemoteCatalog, error)) error
}

type RemoteAttacher interface {
	AttachRemoteSession(
		ctx context.Context,
		target session.Session,
		paneID string,
	) (tea.ExecCommand, error)
}

type OriginBridgeService interface {
	LoadOriginSessions(
		ctx context.Context,
	) (originLabel string, sessions []session.Session, err error)
}

type WorkingDirectoryService interface {
	GetWorkingDirectory() (string, error)
}

type InboxStore interface {
	LoadInbox(ctx context.Context) (inbox.State, error)
	UpdateInbox(ctx context.Context, change func(*inbox.State) error) (inbox.State, error)
}

type StateStore interface {
	UpdateModelState(ctx context.Context, update session.StateUpdate) error
	// DeferAgentViews returns true when the store persists the views after the model exits, so a
	// popup never holds its close on a history write.
	DeferAgentViews(views []AgentView) bool
}

type AgentView struct {
	Session session.Identity
	PaneID  string
}

type WorkSource interface {
	LoadWork(ctx context.Context) ([]work.Item, error)
	SyncWork(ctx context.Context) (bool, error)
}

type RemoteOpener interface {
	OpenRemote(ctx context.Context, connectionID string, target string) error
}

type Services struct {
	Catalog          CatalogSource
	Detector         TmuxDetector
	Enterer          SessionEnterer
	Actions          action.Dispatcher
	Panes            PaneService
	Agents           AgentSource
	Tasks            TaskSource
	Work             WorkSource
	Inbox            InboxStore
	Evidence         EvidenceSource
	AgentWatcher     AgentWatcher
	Remote           RemoteCatalogSource
	RemoteWatcher    RemoteCatalogWatcher
	RemoteAttach     RemoteAttacher
	RemoteOpen       RemoteOpener
	OriginBridge     OriginBridgeService
	WorkingDirectory WorkingDirectoryService
	State            StateStore
}

func validateServices(services Services) error {
	if services.Catalog == nil ||
		services.Detector == nil ||
		services.Panes == nil ||
		services.WorkingDirectory == nil ||
		services.State == nil {
		return errIncompleteServices
	}

	return nil
}
