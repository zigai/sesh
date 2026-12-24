//go:build linux || darwin

package task

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
)

const (
	OptionPopupPane = "@sesh_popup_pane"
	OptionPopupDir  = "@sesh_popup_dir"
)

func ParkedPopupWindowName(
	scope string,
	windowID string,
	sessionID string,
	dir string,
	taskID string,
) string {
	if taskID != "" {
		return PopupSessionName(taskID)
	}

	switch scope {
	case config.PopupScopeDirectory:
		return DirPopupSessionName(dir)
	case config.PopupScopeSession:
		if sessionID != "" {
			return popupSesSessionPrefix + strings.TrimPrefix(sessionID, "$")
		}

		return DirPopupSessionName(dir)
	default:
		if windowID != "" {
			return popupWinSessionPrefix + strings.TrimPrefix(windowID, "@")
		}

		return DirPopupSessionName(dir)
	}
}

type ParkedPopups struct {
	server *gotmux.Server
}

func NewParkedPopups(server *gotmux.Server) ParkedPopups {
	return ParkedPopups{server: server}
}

func (p ParkedPopups) EnsurePane(
	ctx context.Context,
	target PopupTarget,
	size gotmux.Size,
) (gotmux.PaneID, bool, error) {
	parkingFilter := gotmux.Format(
		"#{==:#{session_name}," + tmuxserver.PopupParkingSessionName + "}",
	)

	res, err := p.server.Read(ctx, gotmux.ReadRequest{
		Sessions: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      parkingFilter,
			ExtraFields: nil,
		}),
		Windows: gotmux.UnavailableValue[gotmux.QueryOptions](),
		Panes: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      parkingFilter,
			ExtraFields: []string{"window_name"},
		}),
		Clients:              gotmux.UnavailableValue[gotmux.QueryOptions](),
		ServerUserOptions:    nil,
		GlobalSessionOptions: nil,
	})
	if err != nil {
		return "", false, taskError("open_task_popup", err)
	}

	for _, pane := range res.Panes {
		if rawName, ok := pane.Raw("window_name"); ok && string(rawName) == target.SessionName {
			return pane.ID, pane.PID == 0, nil
		}
	}

	tmuxEnv := map[string]string{
		"TMUX_POPUP":     "1",
		"TMUX_POPUP_DIR": target.Directory,
	}
	maps.Copy(tmuxEnv, target.Env)

	if len(res.Sessions) == 0 {
		paneID, createErr := p.createParkingSessionWindow(
			ctx,
			target.SessionName,
			target.Directory,
			gotmux.Program{},
			nil,
			tmuxEnv,
			size,
		)
		if createErr != nil {
			return "", false, taskError("open_task_popup", createErr)
		}

		return paneID, false, nil
	}

	paneID, createErr := p.createParkingWindow(
		ctx,
		res.Sessions[0].Handle(),
		target.SessionName,
		target.Directory,
		gotmux.Program{},
		nil,
		tmuxEnv,
		size,
	)
	if createErr != nil {
		return "", false, taskError("open_task_popup", createErr)
	}

	return paneID, false, nil
}

func (p ParkedPopups) OpenRunWindow(
	ctx context.Context,
	record Record,
	name string,
	argv []string,
	env map[string]string,
	size gotmux.Size,
) (gotmux.PaneID, error) {
	shell, err := defaultShell(ctx, p.server)
	if err != nil {
		return "", taskError("open_task_action", err)
	}

	windowName := PopupSessionName(record.ID) + "-" + name
	parkingFilter := gotmux.Format(
		"#{==:#{session_name}," + tmuxserver.PopupParkingSessionName + "}",
	)

	res, err := p.server.Read(ctx, gotmux.ReadRequest{
		Sessions: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      parkingFilter,
			ExtraFields: nil,
		}),
		Windows: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      parkingFilter,
			ExtraFields: nil,
		}),
		Panes:                gotmux.UnavailableValue[gotmux.QueryOptions](),
		Clients:              gotmux.UnavailableValue[gotmux.QueryOptions](),
		ServerUserOptions:    nil,
		GlobalSessionOptions: nil,
	})
	if err != nil {
		return "", taskError("open_task_action", err)
	}

	sessions := res.Sessions
	closedPrevious := false

	for _, win := range res.Windows {
		if win.Name == windowName {
			if killErr := win.Handle().
				Kill(ctx); killErr != nil &&
				!errors.Is(killErr, gotmux.ErrNotFound) {
				return "", taskError(
					"open_task_action",
					fmt.Errorf("close previous run: %w", killErr),
				)
			}

			closedPrevious = true
		}
	}

	// Closing the parking session's last window destroys the session.
	if closedPrevious {
		sessions, err = p.server.SessionsWith(ctx, gotmux.QueryOptions{
			Filter:      parkingFilter,
			ExtraFields: nil,
		})
		if err != nil {
			return "", taskError("open_task_action", err)
		}
	}

	program := shellProgram(shell, argv)
	tmuxEnv := Env(record)

	if len(sessions) == 0 {
		paneID, createErr := p.createParkingSessionWindow(
			ctx,
			windowName,
			record.Directory,
			program,
			env,
			tmuxEnv,
			size,
		)
		if createErr != nil {
			return "", taskError("open_task_action", createErr)
		}

		return paneID, nil
	}

	paneID, createErr := p.createParkingWindow(
		ctx,
		sessions[0].Handle(),
		windowName,
		record.Directory,
		program,
		env,
		tmuxEnv,
		size,
	)
	if createErr != nil {
		return "", taskError("open_task_action", createErr)
	}

	return paneID, nil
}

func (p ParkedPopups) BindOption(
	ctx context.Context,
	scope string,
	windowID gotmux.WindowID,
	sessionID gotmux.SessionID,
	dir string,
	taskID string,
	paneID gotmux.PaneID,
) error {
	if taskID == "" && scope == config.PopupScopeSession && sessionID != "" {
		return p.bindSessionOption(ctx, sessionID, windowID, paneID)
	}

	return p.bindWindowOption(ctx, scope, windowID, dir, taskID, paneID)
}

func (p ParkedPopups) Attach(
	ctx context.Context,
	client gotmux.Client,
	paneID gotmux.PaneID,
	widthPct int,
	heightPct int,
) error {
	cmd, err := gotmux.NewCommand(
		"display-popup",
		"-E",
		"-c",
		string(client.Name()),
		"-x",
		"C",
		"-y",
		"C",
		"-w",
		strconv.Itoa(widthPct)+"%",
		"-h",
		strconv.Itoa(heightPct)+"%",
		"-p",
		string(paneID),
	)
	if err != nil {
		return fmt.Errorf("build display-popup attach command: %w", err)
	}

	if _, err := p.server.Run(ctx, cmd); err != nil {
		return fmt.Errorf("attach parked popup pane: %w", err)
	}

	return nil
}

func (p ParkedPopups) CloseModal(ctx context.Context, client gotmux.Client) error {
	cmd, err := gotmux.NewCommand("display-popup", "-C", "-c", string(client.Name()))
	if err != nil {
		return fmt.Errorf("build display-popup close command: %w", err)
	}

	if _, err := p.server.Run(ctx, cmd); err != nil {
		return fmt.Errorf("close modal popup: %w", err)
	}

	return nil
}

func (p ParkedPopups) WindowModalPane(
	ctx context.Context,
	windowID gotmux.WindowID,
) (gotmux.PaneID, error) {
	if windowID == "" {
		return "", nil
	}

	records, err := p.server.QueryRecords(ctx, gotmux.RecordQuery{
		Kind:   gotmux.ObjectKindWindow,
		Fields: []string{"window_modal_pane"},
		Filter: gotmux.Format("#{==:#{window_id}," + string(windowID) + "}"),
	})
	if err != nil {
		return "", fmt.Errorf("query window modal pane: %w", err)
	}

	if len(records.Rows) == 0 {
		return "", nil
	}

	return gotmux.PaneID(strings.TrimSpace(records.Rows[0]["window_modal_pane"])), nil
}

func (p ParkedPopups) CloseTaskPopup(ctx context.Context, taskID string) error {
	if p.server == nil || taskID == "" {
		return nil
	}

	parkingFilter := gotmux.Format(
		"#{==:#{session_name}," + tmuxserver.PopupParkingSessionName + "}",
	)

	res, err := p.server.Read(ctx, gotmux.ReadRequest{
		Sessions: gotmux.UnavailableValue[gotmux.QueryOptions](),
		Windows: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      parkingFilter,
			ExtraFields: nil,
		}),
		Panes:                gotmux.UnavailableValue[gotmux.QueryOptions](),
		Clients:              gotmux.UnavailableValue[gotmux.QueryOptions](),
		ServerUserOptions:    nil,
		GlobalSessionOptions: nil,
	})
	if err != nil {
		if errors.Is(err, gotmux.ErrNoServer) {
			return nil
		}

		return taskError("close_task_popup", err)
	}

	exact := PopupSessionName(taskID)
	prefix := exact + "-"

	for _, win := range res.Windows {
		if win.Name == exact || strings.HasPrefix(win.Name, prefix) {
			if killErr := win.Handle().
				Kill(ctx); killErr != nil &&
				!errors.Is(killErr, gotmux.ErrNotFound) {
				return taskError("close_task_popup", killErr)
			}
		}
	}

	return nil
}

func (p ParkedPopups) PruneOrphaned(ctx context.Context) error {
	if p.server == nil {
		return nil
	}

	res, err := p.server.Read(ctx, gotmux.ReadRequest{
		Sessions: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      "",
			ExtraFields: nil,
		}),
		Windows: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      "",
			ExtraFields: nil,
		}),
		Panes:                gotmux.UnavailableValue[gotmux.QueryOptions](),
		Clients:              gotmux.UnavailableValue[gotmux.QueryOptions](),
		ServerUserOptions:    nil,
		GlobalSessionOptions: nil,
	})
	if err != nil {
		if errors.Is(err, gotmux.ErrNoServer) {
			return nil
		}

		return taskError("prune_task_popups", err)
	}

	var parkingSessionID gotmux.SessionID

	liveSessions := make(map[string]bool, len(res.Sessions))
	for _, sess := range res.Sessions {
		if tmuxserver.IsInternalSession(sess.Name) {
			parkingSessionID = sess.ID
			continue
		}

		liveSessions[string(sess.ID)] = true
	}

	if parkingSessionID == "" {
		return nil
	}

	parkingWindows := make(map[gotmux.WindowID]bool)
	liveWindows := make(map[string]bool, len(res.Windows))

	for _, link := range res.Links {
		if link.SessionID == parkingSessionID {
			parkingWindows[link.WindowID] = true
			continue
		}

		liveWindows[string(link.WindowID)] = true
	}

	for _, win := range res.Windows {
		if !parkingWindows[win.ID] {
			continue
		}

		if isOrphanedPopupSession(
			win.Name,
			popupWinSessionPrefix,
			popupSesSessionPrefix,
			liveWindows,
			liveSessions,
		) {
			_ = win.Handle().Kill(ctx)
		}
	}

	return nil
}

func (p ParkedPopups) bindSessionOption(
	ctx context.Context,
	sessionID gotmux.SessionID,
	windowID gotmux.WindowID,
	paneID gotmux.PaneID,
) error {
	sess, err := p.server.SessionHandle(sessionID)
	if err != nil {
		return taskError("bind_task_popup", err)
	}

	if err := sess.Options().SetUser(ctx, OptionPopupPane, string(paneID)); err != nil {
		return taskError("bind_task_popup", err)
	}

	p.clearWindowOptions(ctx, windowID)

	return nil
}

func (p ParkedPopups) clearWindowOptions(ctx context.Context, windowID gotmux.WindowID) {
	if windowID == "" {
		return
	}

	win, err := p.server.WindowHandle(windowID)
	if err != nil {
		return
	}

	_ = win.Options().UnsetUser(ctx, OptionPopupPane)
	_ = win.Options().UnsetUser(ctx, OptionPopupDir)
}

func (p ParkedPopups) bindWindowOption(
	ctx context.Context,
	scope string,
	windowID gotmux.WindowID,
	dir string,
	taskID string,
	paneID gotmux.PaneID,
) error {
	if windowID == "" {
		return nil
	}

	win, err := p.server.WindowHandle(windowID)
	if err != nil {
		return taskError("bind_task_popup", err)
	}

	if err := win.Options().SetUser(ctx, OptionPopupPane, string(paneID)); err != nil {
		return taskError("bind_task_popup", err)
	}

	if taskID == "" && scope == config.PopupScopeDirectory {
		if err := win.Options().SetUser(ctx, OptionPopupDir, dir); err != nil {
			return taskError("bind_task_popup", err)
		}

		return nil
	}

	_ = win.Options().UnsetUser(ctx, OptionPopupDir)

	return nil
}

func (p ParkedPopups) createParkingSessionWindow(
	ctx context.Context,
	windowName string,
	dir string,
	program gotmux.Program,
	env map[string]string,
	tmuxEnv map[string]string,
	size gotmux.Size,
) (gotmux.PaneID, error) {
	created, err := p.server.NewSession(ctx, gotmux.NewSessionOptions{
		Name:    tmuxserver.PopupParkingSessionName,
		Dir:     dir,
		Window:  windowName,
		Program: program,
		Env:     env,
		TmuxEnv: tmuxEnv,
		Size:    size,
		Start:   gotmux.StartPolicyExistingOnly,
		Group:   "",
	})
	if err != nil {
		return "", fmt.Errorf("create popup parking session: %w", err)
	}

	p.configureParkingSession(ctx, created.ID())

	records, err := p.server.QueryRecords(ctx, gotmux.RecordQuery{
		Kind:   gotmux.ObjectKindPane,
		Fields: []string{"pane_id"},
		Filter: gotmux.Format("#{==:#{session_id}," + string(created.ID()) + "}"),
	})
	if err != nil {
		return "", fmt.Errorf("locate parked popup pane: %w", err)
	}

	if len(records.Rows) == 0 || records.Rows[0]["pane_id"] == "" {
		return "", fmt.Errorf("locate parked popup pane: %w", gotmux.ErrNotFound)
	}

	return gotmux.PaneID(records.Rows[0]["pane_id"]), nil
}

func (p ParkedPopups) createParkingWindow(
	ctx context.Context,
	parking gotmux.Session,
	windowName string,
	dir string,
	program gotmux.Program,
	env map[string]string,
	tmuxEnv map[string]string,
	size gotmux.Size,
) (gotmux.PaneID, error) {
	link, err := parking.NewWindow(ctx, gotmux.NewWindowOptions{
		Name:    windowName,
		Dir:     dir,
		Program: program,
		Env:     env,
		TmuxEnv: tmuxEnv,
		Index:   nil,
		Before:  false,
		After:   false,
		Select:  false,
	})
	if err != nil {
		return "", fmt.Errorf("create parked popup window: %w", err)
	}

	win := link.Window()
	if size.Width > 0 && size.Height > 0 {
		if resizeCmd, cmdErr := gotmux.NewCommand(
			"resize-window",
			"-t",
			string(win.ID()),
			"-x",
			strconv.Itoa(size.Width),
			"-y",
			strconv.Itoa(size.Height),
		); cmdErr == nil {
			_, _ = p.server.Run(ctx, resizeCmd)
		}
	}

	panes, err := win.Panes(ctx)
	if err != nil {
		return "", fmt.Errorf("locate parked popup window pane: %w", err)
	}

	if len(panes) == 0 {
		return "", fmt.Errorf("locate parked popup window pane: %w", gotmux.ErrNotFound)
	}

	return panes[0].ID, nil
}

func (p ParkedPopups) configureParkingSession(
	ctx context.Context,
	sessionID gotmux.SessionID,
) {
	target := string(sessionID)

	for _, args := range [][]string{
		{"set-option", "-t", target, "window-size", "manual"},
		{"set-option", "-t", target, "-w", "automatic-rename", "off"},
		{"set-option", "-t", target, "-w", "allow-rename", "off"},
	} {
		if cmd, err := gotmux.NewCommand(args[0], args[1:]...); err == nil {
			_, _ = p.server.Run(ctx, cmd)
		}
	}
}
