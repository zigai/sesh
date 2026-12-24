//go:build linux || darwin

package session

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/snapshot/store"
)

const (
	maxCatalogInventory               = 4096
	CatalogStatusComplete      CatalogStatus = "complete"
	CatalogStatusPartial       CatalogStatus = "partial"
	CatalogStatusFailed        CatalogStatus = "failed"
)

var ErrCurrentSessionAmbiguous = errors.New("current pane belongs to multiple sessions")

var (
	ErrCatalogLimitExceeded  = errors.New("catalog inventory limit exceeded")
	ErrServerIdentityChanged = errors.New("tmux server runtime identity changed during observation")
	ErrEmptyRepositorySource = errors.New("repository source cannot be empty")
)

type CatalogStatus string

type SavedSnapshots interface {
	ReadCurrentListing(ctx context.Context) (store.Listing, error)
	ReadListing(ctx context.Context, id string) (store.Listing, error)
}

type CatalogOptions struct {
	Server           *gotmux.Server
	Repository       SavedSnapshots
	RepositorySource string
	GenerationID     string
	CurrentPane      string
	CurrentSessionID string
	// Prefetch, when set, supplies a tmux read taken before the call, so the live listing need
	// not wait on its own. It reports false when it holds no read; the listing then reads Server,
	// unless Prefetch also returned an error, which fails the live listing. A read it holds
	// carries the error that read ended with.
	//exhaustruct:optional
	Prefetch func(context.Context) (gotmux.ReadResult, bool, error)
}

type CatalogResult struct {
	Sessions []Session     `json:"sessions"`
	Status   CatalogStatus `json:"status"`
	LiveErr  error         `json:"-"`
	SavedErr error         `json:"-"`
}

type catalogWindowLink struct {
	sessionID gotmux.SessionID
	windowID  gotmux.WindowID
}

func ListCatalog(ctx context.Context, opts CatalogOptions) (CatalogResult, error) {
	result := CatalogResult{
		Sessions: nil,
		Status:   CatalogStatusComplete,
		LiveErr:  nil,
		SavedErr: nil,
	}

	var (
		liveSessions  []Session
		liveErr       error
		savedSessions []Session
		savedErr      error
		loaders       sync.WaitGroup
	)

	loaders.Go(func() {
		liveSessions, liveErr = fetchLiveSessions(
			ctx,
			opts.Server,
			opts.Prefetch,
			opts.CurrentPane,
			opts.CurrentSessionID,
		)
	})
	loaders.Go(func() {
		savedSessions, savedErr = fetchSavedSessions(
			ctx,
			opts.Repository,
			opts.RepositorySource,
			opts.GenerationID,
		)
	})
	loaders.Wait()

	result.LiveErr = liveErr
	result.SavedErr = savedErr

	requested, failed := countConstituents(
		opts.hasLiveSource(),
		opts.Repository,
		result.LiveErr,
		result.SavedErr,
	)
	combined, combinedExceeded := combineCatalogSessions(liveSessions, savedSessions)
	result.Sessions = combined

	limitExceeded := errors.Is(liveErr, ErrCatalogLimitExceeded) ||
		errors.Is(savedErr, ErrCatalogLimitExceeded) ||
		combinedExceeded

	if failed > 0 && failed == requested && !limitExceeded && len(result.Sessions) == 0 {
		result.Status = CatalogStatusFailed
		cause := selectCatalogError(result.LiveErr, result.SavedErr)

		return result, oops.In("session").
			Code("catalog_failed").
			With("operation", "list_catalog").
			Wrap(cause)
	}

	if failed > 0 || limitExceeded {
		result.Status = CatalogStatusPartial

		cause := selectCatalogError(result.LiveErr, result.SavedErr)
		if cause == nil && limitExceeded {
			cause = ErrCatalogLimitExceeded
		}

		return result, oops.In("session").
			Code("catalog_failed").
			With("operation", "list_catalog").
			Wrap(cause)
	}

	return result, nil
}

func CatalogLiveExtraFields() []string {
	return []string{
		"session_name",
		"pane_id",
		"window_name",
		"window_index",
		"pane_current_path",
		"pane_current_command",
		"pane_title",
		"session_last_attached",
	}
}

func ListLive(ctx context.Context, server *gotmux.Server, currentPane string) ([]Session, error) {
	return listLive(ctx, server, currentPane, "")
}

func ListSaved(
	ctx context.Context,
	repo SavedSnapshots,
	source string, generationID string,
) ([]Session, error) {
	if repo == nil {
		return nil, nil
	}

	if strings.TrimSpace(source) == "" || !utf8.ValidString(source) {
		return nil, oops.In("session").
			Code("catalog_failed").
			With("operation", "list_saved").
			Wrap(ErrEmptyRepositorySource)
	}

	listing, err := loadSavedListing(ctx, repo, generationID)
	if err != nil {
		return nil, oops.In("session").
			Code("catalog_failed").
			With("operation", "list_saved").
			Wrap(err)
	}

	genID := listing.Generation.ID
	limitHit := len(listing.Sessions) > maxCatalogInventory
	count := min(len(listing.Sessions), maxCatalogInventory)
	result := make([]Session, 0, count)

	activityTime := time.Unix(0, listing.FinishedUnixNano)
	if listing.FinishedUnixNano == 0 && listing.StartedUnixNano != 0 {
		activityTime = time.Unix(0, listing.StartedUnixNano)
	}

	for i := range count {
		ms := listing.Sessions[i]
		sess := Session{
			ID:                     ms.ID,
			Name:                   string(ms.Name),
			TmuxServerSocket:       "",
			Kind:                   KindSaved,
			Origin:                 OriginLocal,
			Generation:             genID,
			RepositorySource:       source,
			NameRaw:                RawBytes(slices.Clone(ms.Name)),
			PathRaw:                RawBytes(slices.Clone(ms.Directory)),
			RuntimeIdentity:        zeroRuntimeIdentity(),
			RemoteStatus:           RemoteStatusAvailable,
			WindowCount:            ms.Windows,
			Attached:               false,
			Activity:               activityTime,
			Current:                false,
			ActivePaneID:           "",
			ActiveWindowName:       "",
			ActiveWindowIndex:      "",
			ActivePanePath:         string(ms.Directory),
			ActivePaneCommand:      "",
			ActivePaneTitle:        "",
			AgentTotal:             0,
			AgentActive:            0,
			AgentWaiting:           0,
			AgentFailed:            0,
			AgentInterrupted:       0,
			AgentUnknown:           0,
			AgentIdleSince:         time.Time{},
			AgentWaitingSince:      time.Time{},
			AgentActivityChangedAt: time.Time{},
			Agents:                 nil,
		}
		result = append(result, sess)
	}

	if limitHit {
		return result, ErrCatalogLimitExceeded
	}

	return result, nil
}

func listLive(
	ctx context.Context,
	server *gotmux.Server,
	currentPane string, currentSessionID string,
) ([]Session, error) {
	if server == nil {
		return nil, nil
	}

	sessionInfos, err := server.SessionsWith(ctx, gotmux.QueryOptions{
		ExtraFields: CatalogLiveExtraFields(),
		Filter:      "",
	})
	if err != nil {
		return nil, oops.In("session").
			Code("catalog_failed").
			With("operation", "list_live").
			Wrapf(err, "listing live sessions")
	}

	if len(sessionInfos) == 0 {
		return nil, nil
	}

	identity := sessionInfos[0].Handle().ServerIdentity()

	currentSession, invokingPane, currentErr := catalogInvokingPane(
		ctx,
		server,
		currentPane,
		currentSessionID,
	)

	postProbe, err := server.Probe(ctx)
	if err != nil {
		return nil, oops.In("session").
			Code("catalog_failed").
			With("operation", "list_live").
			Wrapf(err, "post-probe server")
	}

	if !postProbe.Identity.Equal(identity) {
		return nil, oops.In("session").
			Code("catalog_failed").
			With("operation", "list_live").
			Wrap(ErrServerIdentityChanged)
	}

	socket := identity.ReportedSocket
	if socket == "" {
		socket = server.Endpoint().SocketPath
	}

	limitHit := len(sessionInfos) > maxCatalogInventory
	count := min(len(sessionInfos), maxCatalogInventory)

	result := buildLiveRows(sessionInfos[:count], socket, identity, currentSession, invokingPane)

	if limitHit {
		return result, errors.Join(ErrCatalogLimitExceeded, currentErr)
	}

	return result, currentErr
}

func catalogInvokingPane(
	ctx context.Context,
	server *gotmux.Server,
	currentPane string, currentSessionID string,
) (string, string, error) {
	pane := strings.TrimSpace(currentPane)
	currentSession := currentSessionID

	var currentErr error

	if currentSession == "" && pane != "" {
		currentSession, currentErr = resolveCurrentSession(ctx, server, pane)
	}

	if pane == "" || currentSession == "" {
		return currentSession, "", currentErr
	}

	if currentSessionID != "" && !paneLinkedToSession(ctx, server, pane, currentSession) {
		return currentSession, "", currentErr
	}

	return currentSession, pane, currentErr
}

func buildLiveRows(
	infos []gotmux.SessionInfo,
	socket string,
	identity gotmux.ServerIdentity,
	currentSession string, invokingPane string,
) []Session {
	result := make([]Session, 0, len(infos))
	for _, info := range infos {
		if tmuxserver.IsInternalSession(info.Name) {
			continue
		}

		row := buildLiveSession(info, socket, identity, currentSession)
		if row.Current && invokingPane != "" {
			row.ActivePaneID = invokingPane
		}

		result = append(result, row)
	}

	return result
}

func listLiveFromRead(
	ctx context.Context,
	server *gotmux.Server,
	read gotmux.ReadResult, readErr error,
	currentPane string, currentSessionID string,
) ([]Session, error) {
	if readErr != nil {
		return nil, oops.In("session").
			Code("catalog_failed").
			With("operation", "list_live").
			Wrapf(readErr, "listing live sessions")
	}

	sessionInfos := read.Sessions
	if len(sessionInfos) == 0 {
		return nil, nil
	}

	identity := read.Server.Identity
	if identity.PID == 0 {
		identity = sessionInfos[0].Handle().ServerIdentity()
	}

	currentSession, invokingPane, currentErr := catalogInvokingPaneFromRead(
		ctx,
		server,
		read,
		currentPane,
		currentSessionID,
	)

	socket := identity.ReportedSocket
	if socket == "" && server != nil {
		socket = server.Endpoint().SocketPath
	}

	limitHit := len(sessionInfos) > maxCatalogInventory
	count := min(len(sessionInfos), maxCatalogInventory)

	result := buildLiveRows(sessionInfos[:count], socket, identity, currentSession, invokingPane)

	if limitHit {
		return result, errors.Join(ErrCatalogLimitExceeded, currentErr)
	}

	return result, currentErr
}

func catalogInvokingPaneFromRead(
	ctx context.Context,
	server *gotmux.Server,
	result gotmux.ReadResult,
	currentPane string, currentSessionID string,
) (string, string, error) {
	pane := strings.TrimSpace(currentPane)
	currentSession := currentSessionID

	var currentErr error

	windowID, hasWindow := catalogPaneWindowID(result, pane)
	links := catalogWindowLinks(result)

	if currentSession == "" && pane != "" {
		currentSession, currentErr = resolveCatalogCurrentSession(
			ctx,
			server,
			links,
			windowID,
			hasWindow,
			pane,
		)
	}

	if pane == "" || currentSession == "" {
		return currentSession, "", currentErr
	}

	if currentSessionID != "" &&
		!catalogPaneLinkedToSession(ctx, server, links, windowID, hasWindow, pane, currentSession) {
		return currentSession, "", currentErr
	}

	return currentSession, pane, currentErr
}

func resolveCatalogCurrentSession(
	ctx context.Context,
	server *gotmux.Server,
	links []catalogWindowLink,
	windowID gotmux.WindowID,
	hasWindow bool,
	pane string,
) (string, error) {
	if hasWindow && len(links) > 0 {
		resolved, found, err := resolveCurrentSessionFromLinks(links, windowID)
		if err != nil || found {
			return resolved, err
		}
	}

	if server == nil {
		return "", nil
	}

	return resolveCurrentSession(ctx, server, pane)
}

func catalogPaneLinkedToSession(
	ctx context.Context,
	server *gotmux.Server,
	links []catalogWindowLink,
	windowID gotmux.WindowID,
	hasWindow bool,
	pane string,
	sessionID string,
) bool {
	if hasWindow && len(links) > 0 {
		return windowLinkedToSession(links, windowID, sessionID)
	}

	if server == nil {
		return true
	}

	return paneLinkedToSession(ctx, server, pane, sessionID)
}

func catalogPaneWindowID(result gotmux.ReadResult, paneID string) (gotmux.WindowID, bool) {
	if paneID == "" {
		return "", false
	}

	for _, pane := range result.Panes {
		if string(pane.ID) == paneID && pane.WindowID != "" {
			return pane.WindowID, true
		}
	}

	if len(result.Records) > 0 {
		for _, row := range result.Records[0].Rows {
			if row["pane_id"] == paneID && row["window_id"] != "" {
				return gotmux.WindowID(row["window_id"]), true
			}
		}
	}

	return "", false
}

func catalogWindowLinks(result gotmux.ReadResult) []catalogWindowLink {
	if len(result.Links) > 0 {
		links := make([]catalogWindowLink, 0, len(result.Links))
		for _, link := range result.Links {
			links = append(links, catalogWindowLink{
				sessionID: link.SessionID,
				windowID:  link.WindowID,
			})
		}

		return links
	}

	if len(result.Records) == 0 {
		return nil
	}

	rows := result.Records[0].Rows
	links := make([]catalogWindowLink, 0, len(rows))
	seen := make(map[catalogWindowLink]bool, len(rows))

	for _, row := range rows {
		link := catalogWindowLink{
			sessionID: gotmux.SessionID(row["session_id"]),
			windowID:  gotmux.WindowID(row["window_id"]),
		}
		if link.sessionID == "" || link.windowID == "" || seen[link] {
			continue
		}

		seen[link] = true
		links = append(links, link)
	}

	return links
}

func resolveCurrentSessionFromLinks(
	links []catalogWindowLink,
	windowID gotmux.WindowID,
) (string, bool, error) {
	current := ""
	found := false

	for _, link := range links {
		if link.windowID != windowID || link.sessionID == "" {
			continue
		}

		found = true

		id := string(link.sessionID)
		if current != "" && id != current {
			return "", true, ErrCurrentSessionAmbiguous
		}

		current = id
	}

	return current, found, nil
}

func windowLinkedToSession(
	links []catalogWindowLink,
	windowID gotmux.WindowID,
	sessionID string,
) bool {
	for _, link := range links {
		if link.windowID == windowID && string(link.sessionID) == sessionID {
			return true
		}
	}

	return false
}

func (opts CatalogOptions) hasLiveSource() bool {
	return opts.Server != nil || opts.Prefetch != nil
}

func fetchLiveSessions(
	ctx context.Context,
	server *gotmux.Server,
	prefetch func(context.Context) (gotmux.ReadResult, bool, error),
	currentPane string, currentSessionID string,
) ([]Session, error) {
	if server == nil && prefetch == nil {
		return nil, nil
	}

	var (
		read       gotmux.ReadResult
		readErr    error
		prefetched bool
	)

	if prefetch != nil {
		read, prefetched, readErr = prefetch(ctx)
		if !prefetched && readErr != nil {
			return nil, oops.In("session").
				Code("catalog_failed").
				With("operation", "list_live").
				Wrap(readErr)
		}
	}

	var (
		live []Session
		err  error
	)

	if prefetched {
		live, err = listLiveFromRead(ctx, server, read, readErr, currentPane, currentSessionID)
	} else {
		live, err = listLive(ctx, server, currentPane, currentSessionID)
	}

	if err != nil {
		if ServerAbsent(err) {
			return nil, nil
		}

		return live, err
	}

	return live, nil
}

func ServerAbsent(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}

		for _, cause := range causes {
			if !ServerAbsent(cause) {
				return false
			}
		}

		return true
	}

	command, classified := errors.AsType[*gotmux.CommandError](err)
	if classified && command.Timeout != gotmux.TimeoutSourceNone {
		return false
	}

	cause := errors.Unwrap(err)
	if _, nested := errors.AsType[*gotmux.CommandError](cause); nested {
		return ServerAbsent(cause)
	}

	if classified {
		return errors.Is(command.Err, gotmux.ErrNoServer) && absentCommandCauses(command.Err)
	}

	if cause != nil {
		return ServerAbsent(cause)
	}

	return errors.Is(err, gotmux.ErrNoServer)
}

func absentCommandCauses(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if !absentCommandCauses(cause) {
				return false
			}
		}

		return true
	}

	if cause := errors.Unwrap(err); cause != nil {
		return absentCommandCauses(cause)
	}

	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode() == 1
	}

	return errors.Is(err, gotmux.ErrNoServer)
}

func fetchSavedSessions(
	ctx context.Context,
	repo SavedSnapshots,
	source string, genID string,
) ([]Session, error) {
	if repo == nil {
		return nil, nil
	}

	if strings.TrimSpace(source) == "" || !utf8.ValidString(source) {
		return nil, oops.In("session").
			Code("catalog_failed").
			With("operation", "list_saved").
			Wrap(ErrEmptyRepositorySource)
	}

	saved, err := ListSaved(ctx, repo, source, genID)
	if err != nil {
		if genID == "" && onlySessionError(err, store.ErrUnavailable) {
			return nil, nil
		}

		return saved, err
	}

	return saved, nil
}

func countConstituents(
	liveRequested bool,
	repo SavedSnapshots,
	liveErr error, savedErr error,
) (int, int) {
	requested, failed := 0, 0
	if liveRequested {
		requested++

		if liveErr != nil && !errors.Is(liveErr, ErrCatalogLimitExceeded) {
			failed++
		}
	}

	if repo != nil {
		requested++

		if savedErr != nil && !errors.Is(savedErr, ErrCatalogLimitExceeded) {
			failed++
		}
	}

	return requested, failed
}

func selectCatalogError(liveErr error, savedErr error) error {
	switch {
	case liveErr != nil && savedErr != nil:
		return errors.Join(liveErr, savedErr)
	case liveErr != nil:
		return liveErr
	default:
		return savedErr
	}
}

func combineCatalogSessions(live []Session, saved []Session) ([]Session, bool) {
	totalLen := len(live) + len(saved)
	exceeded := totalLen > maxCatalogInventory
	count := min(totalLen, maxCatalogInventory)

	combined := make([]Session, 0, count)
	combined = append(combined, live...)

	remaining := maxCatalogInventory - len(combined)
	if remaining > 0 && len(saved) > 0 {
		if len(saved) > remaining {
			combined = append(combined, saved[:remaining]...)
		} else {
			combined = append(combined, saved...)
		}
	}

	return combined, exceeded
}

func resolveCurrentSession(
	ctx context.Context,
	server *gotmux.Server,
	currentPane string,
) (string, error) {
	pane := strings.TrimSpace(currentPane)
	if pane == "" {
		return "", nil
	}

	paneHandle, err := server.Pane(ctx, gotmux.PaneID(pane))
	if err != nil {
		return "", fmt.Errorf("lookup current pane: %w", err)
	}

	window, err := paneHandle.Window(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve current pane window: %w", err)
	}

	links, err := window.Links(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve current window links: %w", err)
	}

	current := ""

	for _, link := range links {
		id := string(link.Session().ID())
		if current != "" && id != current {
			return "", ErrCurrentSessionAmbiguous
		}

		current = id
	}

	return current, nil
}

func paneLinkedToSession(
	ctx context.Context,
	server *gotmux.Server,
	paneID string, sessionID string,
) bool {
	records, err := server.QueryRecords(ctx, gotmux.RecordQuery{
		Kind:   gotmux.ObjectKindPane,
		Fields: []string{"pane_id"},
		Filter: gotmux.Format(
			"#{&&:#{==:#{pane_id}," + paneID + "},#{==:#{session_id}," + sessionID + "}}",
		),
	})

	return err == nil && len(records.Rows) > 0
}

func loadSavedListing(
	ctx context.Context,
	repo SavedSnapshots,
	generationID string,
) (store.Listing, error) {
	if generationID == "" {
		listing, err := repo.ReadCurrentListing(ctx)
		if err != nil {
			return store.Listing{}, fmt.Errorf("read current generation: %w", err)
		}

		return listing, nil
	}

	listing, err := repo.ReadListing(ctx, generationID)
	if err != nil {
		return store.Listing{}, fmt.Errorf("read generation: %w", err)
	}

	return listing, nil
}

func zeroRuntimeIdentity() RuntimeIdentity {
	return RuntimeIdentity{
		ConnectionID:         "",
		ConnectionLabel:      "",
		ConfigDigest:         "",
		PeerID:               "",
		StreamInstance:       "",
		TmuxServerSocket:     "",
		TmuxServerPID:        0,
		TmuxServerStartedAt:  time.Time{},
		TmuxSessionCreatedAt: time.Time{},
	}
}

func buildLiveSession(
	s gotmux.SessionInfo,
	socket string,
	identity gotmux.ServerIdentity,
	currentSession string,
) Session {
	rawName, hasRawName := s.Raw("session_name")

	var nameRaw RawBytes
	if hasRawName && len(rawName) > 0 {
		nameRaw = slices.Clone(rawName)
	} else {
		nameRaw = slices.Clone([]byte(s.Name))
	}

	paneID, _ := s.Raw("pane_id")
	windowName, _ := s.Raw("window_name")
	windowIndex, _ := s.Raw("window_index")
	panePath, _ := s.Raw("pane_current_path")
	paneCommand, _ := s.Raw("pane_current_command")
	paneTitle, _ := s.Raw("pane_title")

	var pathRaw RawBytes
	if len(panePath) > 0 {
		pathRaw = slices.Clone(panePath)
	}

	current := currentSession != "" && string(s.ID) == currentSession

	return Session{
		ID:               string(s.ID),
		Name:             s.Name,
		TmuxServerSocket: socket,
		Kind:             KindLive,
		Origin:           OriginLocal,
		Generation:       "",
		RepositorySource: "",
		NameRaw:          nameRaw,
		PathRaw:          pathRaw,
		RuntimeIdentity: RuntimeIdentity{
			ConnectionID:         "",
			ConnectionLabel:      "",
			ConfigDigest:         "",
			PeerID:               "",
			StreamInstance:       "",
			TmuxServerSocket:     socket,
			TmuxServerPID:        identity.PID,
			TmuxServerStartedAt:  identity.Started,
			TmuxSessionCreatedAt: s.Created,
		},
		RemoteStatus:           RemoteStatusAvailable,
		WindowCount:            s.WindowCount,
		Attached:               s.Attached > 0,
		Activity:               s.Activity,
		Current:                current,
		ActivePaneID:           string(paneID),
		ActiveWindowName:       string(windowName),
		ActiveWindowIndex:      string(windowIndex),
		ActivePanePath:         string(panePath),
		ActivePaneCommand:      string(paneCommand),
		ActivePaneTitle:        string(paneTitle),
		AgentTotal:             0,
		AgentActive:            0,
		AgentWaiting:           0,
		AgentFailed:            0,
		AgentInterrupted:       0,
		AgentUnknown:           0,
		AgentIdleSince:         time.Time{},
		AgentWaitingSince:      time.Time{},
		AgentActivityChangedAt: time.Time{},
		Agents:                 nil,
	}
}
