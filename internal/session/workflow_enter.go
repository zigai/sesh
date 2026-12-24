//go:build linux || darwin

package session

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"
)

const (
	switchVerifyAttempts = 3
	switchVerifyDelay    = 20 * time.Millisecond
)

// SwitchRequest selects the session to show by exactly one of Name and Target; any other
// combination is refused as an invalid argument.
type SwitchRequest struct {
	// Name is resolved when the switch runs, whichever session incarnation has it.
	Name string
	// Target must be a local live session, and requires Client. When no live session still
	// matches its RuntimeKey (gone, renamed or replaced), the switch fails with
	// ErrSessionNotFound.
	Target *Session
	// Client nil means the invoking client is inferred from the ambient TMUX and TMUX_PANE:
	// the only attached client displaying that pane's session.
	Client *InvokingClient
}

// InvokingClient is the tmux client that asked for a switch. The switch is refused with
// ErrInvokingClientUnavailable when Name is empty or, when OriginSessionID is set, the
// client no longer displays that session.
type InvokingClient struct {
	Name            string
	OriginSessionID string
}

type PopupSwitchRequest struct {
	Target          Session
	ClientName      string
	OriginSessionID string
	PaneID          string
}

type PopupSwitchResult struct {
	Outcome      EnterOutcome
	Client       gotmux.ClientInfo
	ServerPID    int
	TargetPane   *gotmux.PaneInfo
	PreviousPane *gotmux.PaneInfo
	PopupClosed  bool
}

type previousSession struct {
	Name string
	ID   string
}

func (w *Workflow) Create(
	ctx context.Context,
	name string,
	dir string,
) (gotmux.Session, error) {
	ctx = withSessionLog(ctx, name, "")

	sess, err := w.createSession(ctx, name, dir)
	if err != nil {
		return gotmux.Session{}, w.fail(ctx, "create", err)
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "session").
		Str("operation", "create").
		Str("status", "ok").
		Func(sessionLogFields(withSessionLog(ctx, name, string(sess.ID())))).
		Msg("session created")

	return sess, nil
}

func (w *Workflow) EnterOrCreate(
	ctx context.Context,
	name string, dir string,
) (EnterOutcome, error) {
	out := EnterOutcome{
		SessionName: name,
		SessionID:   "",
		Action:      EnterNone,
		Created:     false,
		Started:     false,
		Client:      "",
		Hooks:       HookSummary{Attempted: 0, Completed: 0, Failed: 0, TimedOut: 0},
	}

	if err := validateSessionName(name); err != nil {
		return out, oops.In("session").Code("invalid_argument").Wrap(err)
	}

	ctx = withSessionLog(ctx, name, "")

	if w.server == nil {
		return out, w.fail(
			ctx,
			"enter",
			oops.In("session").Code("endpoint_required").Wrap(errServerRequired),
		)
	}

	if !w.insideTmux() {
		if err := validateTerminalStreams(w.terminalStreams()); err != nil {
			return out, w.fail(
				ctx,
				"enter",
				oops.In("session").
					Code("terminal_required").
					With("operation", "validate_terminals").
					Wrap(err),
			)
		}
	}

	exists, err := w.sessionExists(ctx, name)
	if err != nil {
		return out, w.fail(ctx, "enter", err)
	}

	if !exists {
		if _, err := w.createSession(ctx, name, dir); err != nil {
			return out, w.fail(ctx, "enter", err)
		}

		out.Created = true
	}

	entered, enterErr := w.Enter(ctx, name)
	if entered.SessionName == "" {
		entered.SessionName = name
	}

	entered.Created = out.Created

	return entered, enterErr
}

// Enter switches to the named session inside tmux and attaches to it outside tmux.
func (w *Workflow) Enter(ctx context.Context, name string) (EnterOutcome, error) {
	if w.insideTmux() {
		return w.Switch(ctx, SwitchRequest{Name: name, Target: nil, Client: nil})
	}

	return w.Attach(ctx, name)
}

func (w *Workflow) Switch(ctx context.Context, req SwitchRequest) (EnterOutcome, error) {
	if (req.Name == "") == (req.Target == nil) {
		return EnterOutcome{}, oops.In("session").
			Code("invalid_argument").
			With("operation", "select_target").
			Wrap(gotmux.ErrInvalidArgument)
	}

	if req.Client != nil && req.Client.Name == "" {
		return EnterOutcome{}, invokingClientUnavailable()
	}

	if req.Target == nil {
		return w.switchSessionOutcome(ctx, req.Name, req.Client)
	}

	if req.Client == nil {
		return EnterOutcome{}, invokingClientUnavailable()
	}

	return w.switchTarget(ctx, *req.Target, *req.Client)
}

func (w *Workflow) switchTarget(
	ctx context.Context,
	expected Session,
	invoking InvokingClient,
) (EnterOutcome, error) {
	out := newSessionSwitchOutcome(expected.Name)
	ctx = withSessionLog(ctx, expected.Name, expected.ID)

	if err := validateLiveSwitchTarget(expected); err != nil {
		return out, w.fail(ctx, "switch", classifySessionError(err))
	}

	if w.server == nil {
		return out, w.fail(
			ctx,
			"switch",
			oops.In("session").Code("endpoint_required").Wrap(errServerRequired),
		)
	}

	target, client, previous, _, err := w.validateClientSwitchTarget(
		ctx,
		expected,
		invoking.Name,
		invoking.OriginSessionID,
		"",
	)
	if err != nil {
		return out, w.fail(ctx, "switch", err)
	}

	return w.switchSessionOutcomeWithClient(ctx, out, target, client, previous)
}

func invokingClientUnavailable() error {
	return oops.In("session").
		Code("client_unavailable").
		With("operation", "select_client").
		Wrap(ErrInvokingClientUnavailable)
}

func (w *Workflow) SwitchPopupClient(
	ctx context.Context,
	req PopupSwitchRequest,
) (PopupSwitchResult, error) {
	var result PopupSwitchResult

	ctx = withSessionLog(ctx, req.Target.Name, req.Target.ID)

	if err := w.validatePopupSwitchRequest(ctx, req); err != nil {
		result.Outcome = newSessionSwitchOutcome(req.Target.Name)

		return result, err
	}

	out := newSessionSwitchOutcome(req.Target.Name)

	target, client, previous, panes, err := w.validateClientSwitchTarget(
		ctx,
		req.Target,
		req.ClientName,
		req.OriginSessionID,
		req.PaneID,
	)
	if err != nil {
		result.Outcome = out

		return result, w.fail(ctx, "switch", err)
	}

	result.Client = client
	result.ServerPID = target.ServerIdentity().PID
	out.SessionID = string(target.ID())
	out.Client = string(client.Name)

	var targetPane, prevPane *gotmux.PaneInfo
	if req.PaneID != "" {
		targetPane, prevPane = resolveSwitchPanes(panes, req.Target.ID, req.Target.Name, req.PaneID)
		if targetPane == nil {
			result.Outcome = out

			return result, w.fail(ctx, "switch", classifySessionError(gotmux.ErrNotFound))
		}

		result.TargetPane = targetPane
		result.PreviousPane = prevPane
	}

	event := HookEvent{
		Name:          EventSessionSwitchPre,
		Phase:         "pre",
		Action:        "switch",
		PrevSession:   previous.Name,
		Session:       out.SessionName,
		PrevSessionID: previous.ID,
		SessionID:     out.SessionID,
		Source:        w.source,
	}

	hasPreHooks := len(w.hooks.SessionSwitchPre) > 0
	if hasPreHooks {
		_ = client.Handle().ClosePopup(ctx)
		result.PopupClosed = true

		preHooks, hookErr := w.runHookBoundary(ctx, event)
		if hookErr != nil {
			result.Outcome = out

			return result, w.fail(ctx, "switch", hookErr)
		}

		out.Hooks = preHooks
	}

	if err := w.runPopupClientSwitch(ctx, client.Handle(), target, !hasPreHooks); err != nil {
		result.Outcome = out

		return result, w.fail(ctx, "switch", err)
	}

	result.PopupClosed = true
	out.Started = true

	var paneErr error
	if targetPane != nil && (prevPane == nil || prevPane.ID != targetPane.ID) {
		paneErr = w.focusPopupSwitchPane(ctx, targetPane, prevPane)
	}

	return w.finalizePopupSwitch(ctx, result, out, event, paneErr)
}

func (w *Workflow) finalizePopupSwitch(
	ctx context.Context,
	result PopupSwitchResult,
	out EnterOutcome,
	event HookEvent,
	paneErr error,
) (PopupSwitchResult, error) {
	if len(w.hooks.SessionSwitchPost) > 0 {
		event.Name, event.Phase = EventSessionSwitchPost, "post"

		postHooks, postErr := w.runHookBoundary(ctx, event)
		out.Hooks = mergeHookSummaries(out.Hooks, postHooks)

		if postErr != nil {
			result.Outcome = out

			return result, w.fail(ctx, "switch", errors.Join(paneErr, postErr))
		}
	}

	if !w.deferSwitchHistory {
		if err := w.recordSwitch(ctx, out.SessionName); err != nil {
			result.Outcome = out

			return result, w.fail(
				ctx,
				"switch",
				errors.Join(
					paneErr,
					oops.In("session").
						Code("history_failed").
						With("operation", "record_switch").
						Wrap(err),
				),
			)
		}
	}

	if paneErr != nil {
		result.Outcome = out

		return result, w.fail(ctx, "switch", paneErr)
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "session").
		Str("operation", "switch").
		Str("status", "ok").
		Func(sessionLogFields(ctx)).
		Msg("session switched")

	result.Outcome = out

	return result, nil
}

func (w *Workflow) validateClientSwitchTarget(
	ctx context.Context,
	expected Session,
	clientName string,
	originSessionID string,
	paneID string,
) (gotmux.Session, gotmux.ClientInfo, previousSession, []gotmux.PaneInfo, error) {
	if !gotmux.SessionID(expected.ID).Valid() {
		return gotmux.Session{}, gotmux.ClientInfo{}, previousSession{}, nil, classifySessionError(
			gotmux.ErrInvalidArgument,
		)
	}

	if !gotmux.ClientName(clientName).Valid() {
		return gotmux.Session{}, gotmux.ClientInfo{}, previousSession{}, nil, oops.In("session").
			Code("client_unavailable").
			With("operation", "select_client").
			Wrap(ErrInvokingClientUnavailable)
	}

	req := gotmux.ReadRequest{
		Sessions: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      gotmux.Format("#{==:#{session_id}," + expected.ID + "}"),
			ExtraFields: nil,
		}),
		Clients: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      "",
			ExtraFields: []string{"session_name"},
		}),
	}

	if paneID != "" && gotmux.PaneID(paneID).Valid() {
		req.Panes = gotmux.PresentValue(gotmux.QueryOptions{
			Filter: gotmux.Format(
				"#{&&:#{==:#{session_id}," + expected.ID + "}," +
					"#{||:#{==:#{pane_id}," + paneID + "},#{&&:#{window_active},#{pane_active}}}}",
			),
			ExtraFields: []string{"window_active"},
		})
	}

	res, err := w.server.Read(ctx, req)
	if err != nil {
		return gotmux.Session{}, gotmux.ClientInfo{}, previousSession{}, nil, classifySessionError(
			err,
		)
	}

	if len(res.Sessions) == 0 {
		return gotmux.Session{}, gotmux.ClientInfo{}, previousSession{}, nil, classifySessionError(
			gotmux.ErrNotFound,
		)
	}

	info := res.Sessions[0]
	target := info.Handle()
	identity := res.Server.Identity

	socket := identity.ReportedSocket
	if socket == "" {
		socket = w.server.Endpoint().SocketPath
	}

	current := buildLiveSession(info, socket, identity, "")
	if current.RuntimeKey() != expected.RuntimeKey() {
		return gotmux.Session{}, gotmux.ClientInfo{}, previousSession{}, nil, classifySessionError(
			gotmux.ErrNotFound,
		)
	}

	client, previous, err := selectOriginClient(res.Clients, clientName, originSessionID)
	if err != nil {
		return gotmux.Session{}, gotmux.ClientInfo{}, previousSession{}, nil, err
	}

	return target, client, previous, res.Panes, nil
}

func selectOriginClient(
	clients []gotmux.ClientInfo,
	clientName string,
	originSessionID string,
) (gotmux.ClientInfo, previousSession, error) {
	for _, client := range clients {
		if string(client.Name) != clientName {
			continue
		}

		displayed, ok := client.SessionID.Get()
		if client.Control || !ok ||
			(originSessionID != "" && string(displayed) != originSessionID) {
			return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
				Code("client_unavailable").
				With("operation", "select_client").
				Wrap(ErrInvokingClientUnavailable)
		}

		sessionID := originSessionID
		if sessionID == "" {
			sessionID = string(displayed)
		}

		originName, ok := client.Raw("session_name")
		if !ok || len(originName) == 0 {
			return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
				Code("invoking_context_failed").
				With("operation", "resolve_invoking_session").
				Wrap(gotmux.ErrProtocol)
		}

		return client, previousSession{Name: string(originName), ID: sessionID}, nil
	}

	return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
		Code("client_unavailable").
		With("operation", "select_client").
		Wrap(ErrInvokingClientUnavailable)
}

func resolveSwitchPanes(
	panes []gotmux.PaneInfo,
	sessionID string,
	sessionName string,
	paneID string,
) (*gotmux.PaneInfo, *gotmux.PaneInfo) {
	var targetPane, prevPane *gotmux.PaneInfo

	for i := range panes {
		pane := &panes[i]

		sid, ok := pane.SessionID.Get()
		if !ok || string(sid) != sessionID {
			continue
		}

		if name, hasName := pane.SessionName.Get(); hasName && sessionName != "" &&
			name != sessionName {
			continue
		}

		if string(pane.ID) == paneID {
			targetPane = pane
		}

		if pane.Active {
			if raw, has := pane.Raw("window_active"); has && strings.TrimSpace(string(raw)) == "1" {
				prevPane = pane
			}
		}
	}

	return targetPane, prevPane
}

func validateLiveSwitchTarget(expected Session) error {
	if expected.Kind != KindLive || expected.Origin != OriginLocal || expected.ID == "" ||
		expected.Name == "" {
		return gotmux.ErrNotFound
	}

	return nil
}

func newSessionSwitchOutcome(name string) EnterOutcome {
	return EnterOutcome{
		SessionName: name,
		SessionID:   "",
		Action:      EnterSwitch,
		Created:     false,
		Started:     false,
		Client:      "",
		Hooks:       HookSummary{Attempted: 0, Completed: 0, Failed: 0, TimedOut: 0},
	}
}

func (w *Workflow) switchSessionOutcome(
	ctx context.Context,
	name string,
	invoking *InvokingClient,
) (EnterOutcome, error) {
	out := newSessionSwitchOutcome(name)
	ctx = withSessionLog(ctx, name, "")

	if w.server == nil {
		return out, w.fail(
			ctx,
			"switch",
			oops.In("session").Code("endpoint_required").Wrap(errServerRequired),
		)
	}

	sess, err := w.server.FindSession(ctx, name)
	if err != nil {
		return out, w.fail(ctx, "switch", classifySessionError(err))
	}

	var (
		client   gotmux.ClientInfo
		previous previousSession
	)

	if invoking != nil {
		client, previous, err = w.clientForSession(ctx, invoking.Name, invoking.OriginSessionID)
	} else {
		client, previous, err = w.invokingClient(ctx)
	}

	if err != nil {
		return out, w.fail(ctx, "switch", err)
	}

	return w.switchSessionOutcomeWithClient(ctx, out, sess, client, previous)
}

func (w *Workflow) switchSessionOutcomeWithClient(
	ctx context.Context,
	out EnterOutcome,
	sess gotmux.Session,
	client gotmux.ClientInfo,
	previous previousSession,
) (EnterOutcome, error) {
	out.SessionID = string(sess.ID())
	out.Client = string(client.Name)
	ctx = withSessionLog(ctx, out.SessionName, out.SessionID)

	event := HookEvent{
		Name:          EventSessionSwitchPre,
		Phase:         "pre",
		Action:        "switch",
		PrevSession:   previous.Name,
		Session:       out.SessionName,
		PrevSessionID: previous.ID,
		SessionID:     out.SessionID,
		Source:        w.source,
	}

	preHooks, err := w.runHookBoundary(ctx, event)
	if err != nil {
		return out, w.fail(ctx, "switch", err)
	}

	out.Hooks = preHooks

	if err := client.Handle().
		Switch(ctx, sess, gotmux.SwitchOptions{ToggleReadOnly: false, PreserveEnvironment: false}); err != nil {
		return out, w.fail(
			ctx,
			"switch",
			oops.In("session").Code("switch_failed").With("operation", "switch_client").Wrap(err),
		)
	}

	out.Started = true

	if err := w.verifyClientSession(ctx, client.Name, sess.ID()); err != nil {
		return out, w.fail(ctx, "switch", err)
	}

	event.Name, event.Phase = EventSessionSwitchPost, "post"

	postHooks, postErr := w.runHookBoundary(ctx, event)
	out.Hooks = mergeHookSummaries(out.Hooks, postHooks)

	if postErr != nil {
		return out, w.fail(ctx, "switch", postErr)
	}

	if !w.deferSwitchHistory {
		if err := w.recordSwitch(ctx, out.SessionName); err != nil {
			return out, w.fail(
				ctx,
				"switch",
				oops.In("session").
					Code("history_failed").
					With("operation", "record_switch").
					Wrap(err),
			)
		}
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "session").
		Str("operation", "switch").
		Str("status", "ok").
		Func(sessionLogFields(ctx)).
		Msg("session switched")

	return out, nil
}

func (w *Workflow) clientForSession(
	ctx context.Context,
	clientName string, originSessionID string,
) (gotmux.ClientInfo, previousSession, error) {
	clientHandle, err := w.server.ClientHandle(gotmux.ClientName(clientName))
	if err != nil {
		return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
			Code("client_unavailable").
			With("operation", "select_client").
			Wrap(ErrInvokingClientUnavailable)
	}

	client, err := clientHandle.InfoWith(
		ctx,
		gotmux.QueryOptions{Filter: "", ExtraFields: []string{"session_name"}},
	)
	if err != nil {
		if errors.Is(err, gotmux.ErrNotFound) || errors.Is(err, gotmux.ErrClientChanged) {
			return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
				Code("client_unavailable").
				With("operation", "select_client").
				Wrap(ErrInvokingClientUnavailable)
		}

		return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
			Code("tmux_failed").
			With("operation", "resolve_client").
			Wrap(err)
	}

	displayed, ok := client.SessionID.Get()
	if client.Control || !ok || (originSessionID != "" && string(displayed) != originSessionID) {
		return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
			Code("client_unavailable").
			With("operation", "select_client").
			Wrap(ErrInvokingClientUnavailable)
	}

	sessionID := originSessionID
	if sessionID == "" {
		sessionID = string(displayed)
	}

	originName, ok := client.Raw("session_name")
	if !ok || len(originName) == 0 {
		return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
			Code("invoking_context_failed").
			With("operation", "resolve_invoking_session").
			Wrap(gotmux.ErrProtocol)
	}

	return client, previousSession{Name: string(originName), ID: sessionID}, nil
}

func (w *Workflow) createSession(
	ctx context.Context,
	name string,
	dir string,
) (gotmux.Session, error) {
	if err := validateSessionName(name); err != nil {
		return gotmux.Session{}, oops.In("session").Code("invalid_argument").Wrap(err)
	}

	if w.server == nil {
		return gotmux.Session{}, oops.In("session").
			Code("endpoint_required").
			Wrap(errServerRequired)
	}

	exists, err := w.sessionExists(ctx, name)
	if err != nil {
		return gotmux.Session{}, err
	}

	if exists {
		return gotmux.Session{}, oops.In("session").
			Code("already_exists").
			Wrapf(ErrSessionAlreadyExists, "session %q already exists", name)
	}

	targetDir := dir
	if targetDir != "" {
		if abs, err := filepath.Abs(targetDir); err == nil {
			targetDir = abs
		}
	}

	sess, err := w.server.NewSession(ctx, gotmux.NewSessionOptions{
		Name:    name,
		Dir:     targetDir,
		Window:  "",
		Program: gotmux.Program{},
		Env:     nil,
		TmuxEnv: nil,
		Size:    gotmux.Size{Width: 0, Height: 0},
		Start:   gotmux.StartPolicyExistingOnly,
		Group:   "",
	})
	if err != nil {
		return gotmux.Session{}, oops.In("session").
			Code("tmux_failed").
			With("operation", "create_session").
			Wrap(err)
	}

	return sess, nil
}

func (w *Workflow) sessionExists(ctx context.Context, name string) (bool, error) {
	if _, err := w.server.FindSession(ctx, name); err != nil {
		if isAbsentSession(err) {
			return false, nil
		}

		return false, classifySessionError(err)
	}

	return true, nil
}

func (w *Workflow) insideTmux() bool {
	return w.getenv("TMUX") != ""
}

func (w *Workflow) terminalStreams() gotmux.Streams {
	return w.streams
}

func (w *Workflow) invokingClient(ctx context.Context) (gotmux.ClientInfo, previousSession, error) {
	env := gotmux.TmuxVars{TMUX: w.getenv("TMUX"), TMUXPane: w.getenv("TMUX_PANE")}

	if env.TMUX == "" {
		return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
			Code("not_inside_tmux").
			Wrap(ErrNotInsideTmux)
	}

	info, err := w.server.CurrentFrom(ctx, env)
	if err != nil {
		return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
			Code("invoking_context_failed").
			With("operation", "resolve_invoking_context").
			Wrap(err)
	}

	session, ok := info.Session.Get()
	if !ok || session.ID == "" {
		return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
			Code("invoking_context_failed").
			With("operation", "resolve_invoking_session").
			Wrap(ErrInvokingClientUnavailable)
	}

	clients, err := w.server.Clients(ctx)
	if err != nil {
		return gotmux.ClientInfo{}, previousSession{}, oops.In("session").
			Code("tmux_failed").
			With("operation", "list_clients").
			Wrap(err)
	}

	candidates := clientsDisplaying(clients, session.ID)
	previous := previousSession{Name: session.Name, ID: string(session.ID)}

	switch len(candidates) {
	case 0:
		return gotmux.ClientInfo{}, previous, oops.In("session").
			Code("client_unavailable").
			With("operation", "select_client").
			Wrap(ErrInvokingClientUnavailable)
	case 1:
		return candidates[0], previous, nil
	default:
		return gotmux.ClientInfo{}, previous, oops.In("session").
			Code("client_ambiguous").
			With("operation", "select_client").
			Wrap(ErrInvokingClientAmbiguous)
	}
}

func clientsDisplaying(clients []gotmux.ClientInfo, session gotmux.SessionID) []gotmux.ClientInfo {
	candidates := make([]gotmux.ClientInfo, 0, 1)

	for _, client := range clients {
		if client.Control {
			continue
		}

		if displayed, ok := client.SessionID.Get(); ok && displayed == session {
			candidates = append(candidates, client)
		}
	}

	return candidates
}

func (w *Workflow) verifyClientSession(
	ctx context.Context,
	name gotmux.ClientName,
	target gotmux.SessionID,
) error {
	for attempt := range switchVerifyAttempts {
		if attempt > 0 {
			if err := sleep(ctx, switchVerifyDelay); err != nil {
				return oops.In("session").
					Code("operation_canceled").
					With("operation", "verify_switch").
					Wrap(err)
			}
		}

		clients, err := w.server.Clients(ctx)
		if err != nil {
			return oops.In("session").
				Code("tmux_failed").
				With("operation", "verify_switch").
				Wrap(err)
		}

		for _, client := range clients {
			if client.Name != name {
				continue
			}

			displayed, ok := client.SessionID.Get()
			if ok && displayed == target {
				return nil
			}
		}
	}

	return oops.In("session").
		Code("switch_unverified").
		With("operation", "verify_switch").
		Wrap(ErrSwitchUnverified)
}

func (w *Workflow) recordSwitch(ctx context.Context, name string) error {
	ident, ok := w.localIdentity(name)
	if !ok {
		return nil
	}

	_, err := w.history.Update(ctx, func(st *State) {
		st.RecordSwitch(ident)
	})

	return err
}

func sleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return oops.In("session").
			Code("operation_canceled").
			With("operation", "wait").
			Wrap(ctx.Err())
	case <-timer.C:
		return nil
	}
}

func (w *Workflow) validatePopupSwitchRequest(
	ctx context.Context,
	req PopupSwitchRequest,
) error {
	if req.ClientName == "" || req.OriginSessionID == "" {
		return invokingClientUnavailable()
	}

	if err := validateLiveSwitchTarget(req.Target); err != nil {
		return w.fail(ctx, "switch", classifySessionError(err))
	}

	if w.server == nil {
		return w.fail(
			ctx,
			"switch",
			oops.In("session").Code("endpoint_required").Wrap(errServerRequired),
		)
	}

	return nil
}

func (w *Workflow) runPopupClientSwitch(
	ctx context.Context,
	client gotmux.Client,
	target gotmux.Session,
	closePopup bool,
) error {
	batch := w.server.Batch()
	if closePopup {
		batch.ClosePopup(client)
	}

	batch.SwitchClient(
		client,
		target,
		gotmux.SwitchOptions{ToggleReadOnly: false, PreserveEnvironment: false},
	)

	if err := batch.Run(ctx); err != nil {
		return oops.In("session").Code("switch_failed").With("operation", "switch_client").Wrap(err)
	}

	return nil
}

func (w *Workflow) focusPopupSwitchPane(
	ctx context.Context,
	targetPane *gotmux.PaneInfo,
	prevPane *gotmux.PaneInfo,
) error {
	batch := w.server.Batch()

	if prevPane == nil || prevPane.WindowID != targetPane.WindowID {
		if winHandle, winErr := w.server.WindowHandle(targetPane.WindowID); winErr == nil {
			batch.SelectWindow(
				winHandle,
				gotmux.SelectWindowOptions{PreserveZoom: false, Last: false},
			)
		}
	}

	batch.SelectPane(
		targetPane.Handle(),
		gotmux.SelectPaneOptions{PreserveZoom: false, Last: false},
	)

	if err := batch.Run(ctx); err != nil {
		return oops.In("session").Code("switch_failed").With("operation", "select_pane").Wrap(err)
	}

	return nil
}

func validateSessionName(name string) error {
	if name == "" || !utf8.ValidString(name) || strings.ContainsAny(name, ":.\\") ||
		looksLikeSessionID(name) {
		return ErrInvalidSessionName
	}

	if strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return ErrInvalidSessionName
	}

	return nil
}

func looksLikeSessionID(name string) bool {
	digits, ok := strings.CutPrefix(name, "$")

	return ok && digits != "" && strings.Trim(digits, "0123456789") == ""
}
