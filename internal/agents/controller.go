//go:build linux || darwin

package agents

import (
	"context"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"
)

const defaultLockTimeout = 3 * time.Second

type controller interface {
	CurrentContext(ctx context.Context) (CurrentContext, error)
	Panes(ctx context.Context) ([]PaneLocation, error)
	SessionWindows(ctx context.Context, sessionID string) ([]SessionWindow, error)
	Activate(ctx context.Context, current CurrentContext, target PaneLocation) error
	History(ctx context.Context, clientKey string) (string, error)
	SetHistory(ctx context.Context, clientKey string, raw string) error
	// UpdateHistories reads both raw values, passes them to update and writes the results
	// together; tmux refuses the write when its server restarted in between. An empty result
	// unsets its key, and an update error leaves both values unchanged.
	UpdateHistories(
		ctx context.Context,
		toggleKey string, historyKey string,
		update func(toggle string, history string) (string, string, error),
	) error
	Lock(ctx context.Context, channel string) error
	Unlock(ctx context.Context, channel string) error
}

type tmuxController struct {
	server *gotmux.Server
	target CurrentTarget
	getenv func(string) string
	//exhaustruct:optional
	mu        sync.Mutex
	serverPID int
}

func newTmuxController(server *gotmux.Server, target CurrentTarget) *tmuxController {
	return &tmuxController{server: server, target: target, getenv: os.Getenv, serverPID: 0}
}

func (c *tmuxController) CurrentContext(ctx context.Context) (CurrentContext, error) {
	if c.server == nil {
		return CurrentContext{}, oops.In("agents").
			Code("endpoint_required").
			With("operation", "current_context").
			Wrap(ErrServerRequired)
	}

	switch {
	case strings.TrimSpace(c.target.PaneID) != "":
		return c.contextFromPaneID(ctx, strings.TrimSpace(c.target.PaneID))
	case strings.TrimSpace(c.target.Client) != "":
		return c.contextFromClient(ctx, strings.TrimSpace(c.target.Client))
	case strings.TrimSpace(c.target.SessionID) != "":
		return c.contextFromSessionID(ctx, gotmux.SessionID(strings.TrimSpace(c.target.SessionID)))
	case strings.TrimSpace(c.target.Session) != "":
		return c.contextFromSessionName(ctx, strings.TrimSpace(c.target.Session))
	}

	if ambient, err := c.ambientContext(ctx); err == nil {
		return ambient, nil
	}

	return c.soleClientContext(ctx)
}

func (c *tmuxController) Panes(ctx context.Context) ([]PaneLocation, error) {
	return ObservePanes(ctx, c.server)
}

func (c *tmuxController) SessionWindows(
	ctx context.Context,
	sessionID string,
) ([]SessionWindow, error) {
	if !gotmux.SessionID(sessionID).Valid() {
		return nil, oops.In("agents").
			Code("session_not_found").
			With("operation", "session_windows").
			Wrap(gotmux.ErrInvalidArgument)
	}

	filter := gotmux.Format("#{==:#{session_id}," + sessionID + "}")

	res, err := c.server.Read(ctx, gotmux.ReadRequest{
		Sessions: gotmux.PresentValue(gotmux.QueryOptions{Filter: filter, ExtraFields: nil}),
		Windows:  gotmux.PresentValue(gotmux.QueryOptions{Filter: filter, ExtraFields: nil}),
	})
	if err != nil {
		return nil, oops.In("agents").
			Code("tmux_failed").
			With("operation", "session_windows").
			Wrap(err)
	}

	if len(res.Sessions) == 0 {
		return nil, oops.In("agents").
			Code("session_not_found").
			With("operation", "session_windows").
			Wrap(gotmux.ErrNotFound)
	}

	sessionName := res.Sessions[0].Name
	windows := make([]SessionWindow, 0, len(res.Links))

	for _, link := range res.Links {
		windows = append(windows, SessionWindow{
			SessionID:   string(link.SessionID),
			SessionName: sessionName,
			WindowID:    string(link.WindowID),
			WindowIndex: strconv.Itoa(link.Index),
		})
	}

	return windows, nil
}

func (c *tmuxController) Activate(
	ctx context.Context,
	current CurrentContext,
	target PaneLocation,
) error {
	if target.SessionID == "" || target.WindowID == "" || target.PaneID == "" {
		return oops.In("agents").
			Code("invalid_target").
			With("operation", "activate").
			Wrap(ErrPaneNotLive)
	}

	batch := c.server.Batch()

	if current.SessionID != target.SessionID {
		if err := c.queueSessionSwitch(ctx, batch, current, target); err != nil {
			return err
		}
	}

	if current.WindowID != target.WindowID {
		window, err := c.server.WindowHandle(gotmux.WindowID(target.WindowID))
		if err != nil {
			return oops.In("agents").
				Code("invalid_target").
				With("operation", "select_window").
				Wrap(err)
		}

		batch.SelectWindow(window, gotmux.SelectWindowOptions{PreserveZoom: false, Last: false})
	}

	pane, err := c.server.PaneHandle(gotmux.PaneID(target.PaneID))
	if err != nil {
		return oops.In("agents").
			Code("invalid_target").
			With("operation", "select_pane").
			Wrap(err)
	}

	batch.SelectPane(pane, gotmux.SelectPaneOptions{PreserveZoom: false, Last: false})

	if err := batch.Run(ctx); err != nil {
		return oops.In("agents").Code("tmux_failed").With("operation", "activate").Wrap(err)
	}

	return nil
}

func (c *tmuxController) History(ctx context.Context, clientKey string) (string, error) {
	option := historyOptionName(clientKey)

	res, err := c.server.Read(ctx, gotmux.ReadRequest{
		GlobalSessionOptions: []string{option},
	})
	if err != nil {
		return "", oops.In("agents").Code("tmux_failed").With("operation", "read_history").Wrap(err)
	}

	raw, ok := res.GlobalSessionOptions[option].Get()
	if !ok {
		return "", nil
	}

	return raw, nil
}

func (c *tmuxController) SetHistory(ctx context.Context, clientKey string, raw string) error {
	option := historyOptionName(clientKey)
	batch := c.server.Batch()

	if raw == "" {
		batch.UnsetGlobalSessionUserOption(option)
	} else {
		batch.SetGlobalSessionUserOption(option, raw)
	}

	if err := batch.Run(ctx); err != nil {
		return oops.In("agents").Code("tmux_failed").With("operation", "write_history").Wrap(err)
	}

	return nil
}

func (c *tmuxController) UpdateHistories(
	ctx context.Context,
	toggleKey string, historyKey string,
	update func(toggle string, history string) (string, string, error),
) error {
	toggleOpt := historyOptionName(toggleKey)
	historyOpt := historyOptionName(historyKey)

	res, err := c.server.Read(ctx, gotmux.ReadRequest{
		GlobalSessionOptions: []string{toggleOpt, historyOpt},
	})
	if err != nil {
		return oops.In("agents").Code("tmux_failed").With("operation", "read_history").Wrap(err)
	}

	rawToggle, _ := res.GlobalSessionOptions[toggleOpt].Get()
	rawHistory, _ := res.GlobalSessionOptions[historyOpt].Get()

	nextToggle, nextHistory, err := update(rawToggle, rawHistory)
	if err != nil {
		return err
	}

	batch := c.server.Batch().GuardServer(res.Server.Identity)

	for _, option := range [][2]string{{toggleOpt, nextToggle}, {historyOpt, nextHistory}} {
		if option[1] == "" {
			batch.UnsetGlobalSessionUserOption(option[0])
		} else {
			batch.SetGlobalSessionUserOption(option[0], option[1])
		}
	}

	if err := batch.Run(ctx); err != nil {
		return oops.In("agents").Code("tmux_failed").With("operation", "write_history").Wrap(err)
	}

	return nil
}

func (c *tmuxController) Lock(ctx context.Context, channel string) error {
	if c.server == nil {
		return oops.In("agents").
			Code("endpoint_required").
			With("operation", "lock").
			Wrap(ErrServerRequired)
	}

	lockCtx := ctx

	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); !ok {
		lockCtx, cancel = context.WithTimeout(ctx, defaultLockTimeout)
		defer cancel()
	}

	if err := c.server.Lock(lockCtx, channel); err != nil {
		return oops.In("agents").Code("tmux_failed").With("operation", "lock").Wrap(err)
	}

	return nil
}

func (c *tmuxController) Unlock(ctx context.Context, channel string) error {
	if c.server == nil {
		return oops.In("agents").
			Code("endpoint_required").
			With("operation", "unlock").
			Wrap(ErrServerRequired)
	}

	if err := c.server.Unlock(ctx, channel); err != nil {
		return oops.In("agents").Code("tmux_failed").With("operation", "unlock").Wrap(err)
	}

	return nil
}

func (c *tmuxController) queueSessionSwitch(
	ctx context.Context,
	batch *gotmux.Batch,
	current CurrentContext,
	target PaneLocation,
) error {
	clientName := current.ClientName
	if clientName == "" {
		clientName = c.soleClientForSession(ctx, current.SessionID)
	}

	if clientName == "" {
		return c.switchSession(ctx, current, target)
	}

	client, err := c.server.ClientHandle(gotmux.ClientName(clientName))
	if err != nil {
		return oops.In("agents").
			Code("client_not_found").
			With("operation", "switch_client").
			Wrap(err)
	}

	sess, err := c.server.SessionHandle(gotmux.SessionID(target.SessionID))
	if err != nil {
		return oops.In("agents").
			Code("invalid_target").
			With("operation", "switch_client").
			Wrap(err)
	}

	batch.SwitchClient(
		client,
		sess,
		gotmux.SwitchOptions{ToggleReadOnly: false, PreserveEnvironment: false},
	)

	return nil
}

func (c *tmuxController) contextFromPaneID(
	ctx context.Context,
	paneID string,
) (CurrentContext, error) {
	panes, err := c.Panes(ctx)
	if err != nil {
		return CurrentContext{}, err
	}

	pane, ok := c.paneLinkForTarget(ctx, panes, paneID)
	if !ok {
		return CurrentContext{}, oops.In("agents").
			Code("pane_not_live").
			With("operation", "current_context").
			Wrap(ErrPaneNotLive)
	}

	if strings.TrimSpace(c.target.Client) == "" {
		return contextFromPane(
			pane,
			c.soleClientForSession(ctx, pane.SessionID),
			c.resolveServerPID(ctx),
		), nil
	}

	client, err := c.contextFromClient(ctx, strings.TrimSpace(c.target.Client))
	if err != nil {
		return CurrentContext{}, err
	}

	if c.target.SessionID == "" && c.target.Session == "" {
		windows, windowErr := c.SessionWindows(ctx, client.SessionID)
		if windowErr != nil {
			return CurrentContext{}, windowErr
		}

		for _, window := range windows {
			if window.WindowID == pane.WindowID {
				pane = retargetToWindow(pane, window)
				break
			}
		}
	}

	current := contextFromPane(pane, client.ClientName, client.ServerPID)
	current.ClientTTY = client.ClientTTY

	return current, nil
}

func (c *tmuxController) paneLinkForTarget(
	ctx context.Context,
	panes []PaneLocation,
	paneID string,
) (PaneLocation, bool) {
	links := FindPanes(panes, paneID, c.socketPath())
	if len(links) == 0 {
		return emptyPaneLocation, false
	}

	requested := strings.TrimSpace(c.target.SessionID)
	if requested == "" {
		requested = strings.TrimSpace(c.target.Session)
	}

	if requested == "" {
		return links[0], true
	}

	for _, link := range links {
		if link.SessionID == requested || link.SessionName == requested {
			return link, true
		}
	}

	sessionID, err := c.sessionIDFor(ctx, requested)
	if err != nil {
		return links[0], true
	}

	windows, err := c.SessionWindows(ctx, sessionID)
	if err != nil {
		return links[0], true
	}

	for _, window := range windows {
		if window.WindowID == links[0].WindowID {
			return retargetToWindow(links[0], window), true
		}
	}

	return links[0], true
}

func (c *tmuxController) sessionIDFor(ctx context.Context, requested string) (string, error) {
	if strings.HasPrefix(requested, "$") {
		return requested, nil
	}

	session, err := c.server.FindSession(ctx, requested)
	if err != nil {
		return "", oops.In("agents").
			Code("session_not_found").
			With("operation", "resolve_session").
			Wrap(err)
	}

	return string(session.ID()), nil
}

func (c *tmuxController) contextFromClient(
	ctx context.Context,
	name string,
) (CurrentContext, error) {
	res, err := c.server.Read(ctx, gotmux.ReadRequest{
		Clients:  gotmux.PresentValue(gotmux.QueryOptions{Filter: "", ExtraFields: nil}),
		Sessions: gotmux.PresentValue(gotmux.QueryOptions{Filter: "", ExtraFields: nil}),
		Windows:  gotmux.PresentValue(gotmux.QueryOptions{Filter: "", ExtraFields: nil}),
		Panes: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      gotmux.Format("#{pane_active}"),
			ExtraFields: []string{"window_active"},
		}),
	})
	if err != nil {
		return CurrentContext{}, oops.In("agents").
			Code("tmux_failed").
			With("operation", "client_info").
			Wrap(err)
	}

	c.cacheServerPID(res.Server.Identity.PID)

	var (
		clientInfo gotmux.ClientInfo
		found      bool
	)

	for _, client := range res.Clients {
		if string(client.Name) == name {
			clientInfo = client
			found = true

			break
		}
	}

	if !found {
		return CurrentContext{}, oops.In("agents").
			Code("client_not_found").
			With("operation", "current_context").
			Wrap(gotmux.ErrNotFound)
	}

	sessionID, ok := clientInfo.SessionID.Get()
	if !ok {
		return CurrentContext{}, oops.In("agents").
			Code("client_detached").
			With("operation", "current_context").
			Wrap(ErrCurrentContextUnknown)
	}

	return activeContextForSession(res, clientInfo, sessionID)
}

func activeContextForSession(
	res gotmux.ReadResult,
	clientInfo gotmux.ClientInfo,
	sessionID gotmux.SessionID,
) (CurrentContext, error) {
	var (
		activeLink gotmux.WindowLinkInfo
		haveLink   bool
	)

	for _, link := range res.Links {
		if link.SessionID == sessionID && link.Active {
			activeLink = link
			haveLink = true

			break
		}
	}

	if !haveLink {
		return CurrentContext{}, oops.In("agents").
			Code("no_active_window").
			With("operation", "current_context").
			Wrap(ErrCurrentContextUnknown)
	}

	sessionName := ""

	for _, sess := range res.Sessions {
		if sess.ID == sessionID {
			sessionName = sess.Name

			break
		}
	}

	for _, pane := range res.Panes {
		if pane.WindowID != activeLink.WindowID || !pane.Active {
			continue
		}

		loc := PaneLocationFromInfo(pane)
		loc.SessionID = string(sessionID)
		loc.WindowIndex = strconv.Itoa(activeLink.Index)

		if sessionName != "" {
			loc.SessionName = sessionName
		}

		current := contextFromPane(loc, string(clientInfo.Name), res.Server.Identity.PID)
		current.ClientTTY = clientInfo.TTY

		return current, nil
	}

	return CurrentContext{}, oops.In("agents").
		Code("no_active_window").
		With("operation", "current_context").
		Wrap(ErrCurrentContextUnknown)
}

func (c *tmuxController) contextFromSessionID(
	ctx context.Context,
	sessionID gotmux.SessionID,
) (CurrentContext, error) {
	if !sessionID.Valid() {
		return CurrentContext{}, oops.In("agents").
			Code("session_not_found").
			With("operation", "current_context").
			Wrap(gotmux.ErrInvalidArgument)
	}

	res, err := c.server.Read(ctx, gotmux.ReadRequest{
		Sessions: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      gotmux.Format("#{==:#{session_id}," + string(sessionID) + "}"),
			ExtraFields: nil,
		}),
		Panes: gotmux.PresentValue(gotmux.QueryOptions{
			Filter: gotmux.Format(
				"#{&&:#{==:#{session_id}," + string(
					sessionID,
				) + "},#{&&:#{window_active},#{pane_active}}}",
			),
			ExtraFields: []string{"window_active"},
		}),
		Clients: gotmux.PresentValue(gotmux.QueryOptions{Filter: "", ExtraFields: nil}),
	})
	if err != nil {
		return CurrentContext{}, oops.In("agents").
			Code("tmux_failed").
			With("operation", "current_context").
			Wrap(err)
	}

	c.cacheServerPID(res.Server.Identity.PID)

	if len(res.Sessions) == 0 {
		return CurrentContext{}, oops.In("agents").
			Code("session_not_found").
			With("operation", "current_context").
			Wrap(gotmux.ErrNotFound)
	}

	if len(res.Panes) == 0 {
		return CurrentContext{}, oops.In("agents").
			Code("no_active_window").
			With("operation", "current_context").
			Wrap(ErrCurrentContextUnknown)
	}

	loc := PaneLocationFromInfo(res.Panes[0])
	if loc.SessionName == "" {
		loc.SessionName = res.Sessions[0].Name
	}

	return contextFromPane(
		loc,
		soleClientInList(res.Clients, string(sessionID)),
		res.Server.Identity.PID,
	), nil
}

func (c *tmuxController) contextFromSessionName(
	ctx context.Context,
	name string,
) (CurrentContext, error) {
	session, err := c.server.FindSession(ctx, name)
	if err != nil {
		return CurrentContext{}, oops.In("agents").
			Code("session_not_found").
			With("operation", "current_context").
			Wrap(err)
	}

	return c.contextFromSessionID(ctx, session.ID())
}

func (c *tmuxController) ambientContext(ctx context.Context) (CurrentContext, error) {
	getenv := c.getenv
	if getenv == nil {
		getenv = os.Getenv
	}

	info, err := c.server.CurrentFrom(
		ctx,
		gotmux.TmuxVars{TMUX: getenv("TMUX"), TMUXPane: getenv("TMUX_PANE")},
	)
	if err != nil {
		return CurrentContext{}, oops.In("agents").
			Code("ambient_unverified").
			With("operation", "current_context").
			Wrap(err)
	}

	if session, ok := info.Session.Get(); ok && !c.paneIsLive(ctx, string(info.Pane.ID)) {
		return c.contextFromSessionID(ctx, session.ID)
	}

	current := CurrentContext{
		ServerSocket: c.socketPath(),
		ClientName:   "",
		ClientTTY:    "",
		SessionID:    "",
		SessionName:  "",
		WindowID:     string(info.Window.ID),
		PaneID:       string(info.Pane.ID),
		PanePID:      info.Pane.PID,
		ServerPID:    c.resolveServerPID(ctx),
	}

	if session, ok := info.Session.Get(); ok {
		current.SessionID = string(session.ID)
		current.SessionName = session.Name
	}

	if link, ok := info.Link.Get(); ok && current.SessionID == "" {
		current.SessionID = string(link.SessionID)
	}

	if !current.Valid() {
		return CurrentContext{}, oops.In("agents").
			Code("ambient_incomplete").
			With("operation", "current_context").
			Wrap(ErrCurrentContextUnknown)
	}

	current.ClientName = c.soleClientForSession(ctx, current.SessionID)

	return current, nil
}

func (c *tmuxController) paneIsLive(ctx context.Context, paneID string) bool {
	if paneID == "" {
		return false
	}

	panes, err := c.Panes(ctx)
	if err != nil {
		return false
	}

	_, ok := FindPane(panes, paneID, c.socketPath())

	return ok
}

func (c *tmuxController) soleClientContext(ctx context.Context) (CurrentContext, error) {
	clients, err := c.server.Clients(ctx)
	if err != nil {
		return CurrentContext{}, oops.In("agents").
			Code("tmux_failed").
			With("operation", "list_clients").
			Wrap(err)
	}

	name := ""

	for _, client := range clients {
		if client.Control {
			continue
		}

		if name != "" {
			return CurrentContext{}, oops.In("agents").
				Code("ambiguous_context").
				With("operation", "current_context").
				Wrap(ErrCurrentContextUnknown)
		}

		name = string(client.Name)
	}

	if name == "" {
		return CurrentContext{}, oops.In("agents").
			Code("no_client").
			With("operation", "current_context").
			Wrap(ErrCurrentContextUnknown)
	}

	return c.contextFromClient(ctx, name)
}

func (c *tmuxController) soleClientForSession(ctx context.Context, sessionID string) string {
	if sessionID == "" {
		return ""
	}

	clients, err := c.server.Clients(ctx)
	if err != nil {
		return ""
	}

	return soleClientInList(clients, sessionID)
}

func soleClientInList(clients []gotmux.ClientInfo, sessionID string) string {
	name := ""

	for _, client := range clients {
		if client.Control {
			continue
		}

		clientSession, ok := client.SessionID.Get()
		if !ok || string(clientSession) != sessionID {
			continue
		}

		if name != "" {
			return ""
		}

		name = string(client.Name)
	}

	return name
}

func (c *tmuxController) switchSession(
	ctx context.Context,
	current CurrentContext,
	target PaneLocation,
) error {
	if current.SessionID == target.SessionID {
		return nil
	}

	session, err := c.server.Session(ctx, gotmux.SessionID(target.SessionID))
	if err != nil {
		return oops.In("agents").Code("invalid_target").With("operation", "switch_client").Wrap(err)
	}

	clientName := current.ClientName
	if clientName == "" {
		clientName = c.soleClientForSession(ctx, current.SessionID)
	}

	if clientName != "" {
		client, err := c.server.Client(ctx, gotmux.ClientName(clientName))
		if err != nil {
			return oops.In("agents").
				Code("client_not_found").
				With("operation", "switch_client").
				Wrap(err)
		}

		if err := client.Switch(
			ctx,
			session,
			gotmux.SwitchOptions{ToggleReadOnly: false, PreserveEnvironment: false},
		); err != nil {
			return oops.In("agents").
				Code("tmux_failed").
				With("operation", "switch_client").
				Wrap(err)
		}

		return nil
	}

	command, err := gotmux.NewCommand("switch-client", "-t", target.SessionID)
	if err != nil {
		return oops.In("agents").
			Code("invalid_command").
			With("operation", "switch_client").
			Wrap(err)
	}

	if err := c.runCommands(ctx, command); err != nil {
		return oops.In("agents").Code("tmux_failed").With("operation", "switch_client").Wrap(err)
	}

	return nil
}

func (c *tmuxController) runCommands(ctx context.Context, commands ...gotmux.Command) error {
	if len(commands) == 0 {
		return nil
	}

	sequence, err := gotmux.Sequence(commands...)
	if err != nil {
		return oops.In("agents").Code("invalid_command").With("operation", "run_sequence").Wrap(err)
	}

	if _, err := c.server.RunSequence(ctx, sequence); err != nil {
		return oops.In("agents").Code("tmux_failed").With("operation", "run_sequence").Wrap(err)
	}

	return nil
}

func (c *tmuxController) socketPath() string {
	if c.server == nil {
		return ""
	}

	return NormalizeServerSocket(c.server.Endpoint().SocketPath)
}

func (c *tmuxController) cacheServerPID(pid int) {
	if pid <= 0 {
		return
	}

	c.mu.Lock()
	c.serverPID = pid
	c.mu.Unlock()
}

func (c *tmuxController) resolveServerPID(ctx context.Context) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.serverPID > 0 {
		return c.serverPID
	}

	if c.server != nil {
		info, err := c.server.Probe(ctx)
		if err == nil && info.Identity.PID > 0 {
			c.serverPID = info.Identity.PID

			return c.serverPID
		}
	}

	return 0
}

func historyOptionName(clientKey string) string {
	if clientKey == "" || clientKey == "global" {
		return navigationHistoryOption
	}

	return "@sesh-agent-history-" + hex.EncodeToString([]byte(clientKey))
}
