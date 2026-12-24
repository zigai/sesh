package task

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/config"
)

const (
	popupSessionPrefix    = "task-"
	popupDirSessionPrefix = "dir-"
	popupWinSessionPrefix = "win-"
	popupSesSessionPrefix = "sess-"
	popupDetachKey        = "C-p"
	popupPickerKey        = "C-o"
	popupNoPrefix         = "None"
	popupDefaultTerm      = "xterm-256color"
	popupDirHashBytes     = 4
	rootKeyTable          = gotmux.KeyTable("root")
	copyModeViTable       = gotmux.KeyTable("copy-mode-vi")
	copyModeTable         = gotmux.KeyTable("copy-mode")

	PopupOuterSocketEnv       = "SESH_OUTER_SOCKET"
	PopupOuterClientEnv       = "SESH_OUTER_CLIENT"
	PopupOuterSessionEnv      = "SESH_OUTER_SESSION"
	PopupOuterWindowEnv       = "SESH_OUTER_WINDOW"
	PopupOuterPaneEnv         = "SESH_OUTER_PANE"
	PopupOuterDirEnv          = "SESH_OUTER_DIR"
	PopupOuterTermEnv         = "SESH_OUTER_TERM"
	PopupOuterTaskEnv         = "SESH_OUTER_TASK"
	popupConfiguredOpt        = "@sesh_popup_defaults_applied"
	popupHandoffConfiguredOpt = "@sesh_popup_handoff_version"
)

var popupDesktopEnv = []string{
	"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS",
	"XDG_CURRENT_DESKTOP", "XDG_SESSION_TYPE", "XDG_SESSION_DESKTOP", "DESKTOP_SESSION",
	"KDE_FULL_SESSION", "KDE_SESSION_VERSION", "KDE_SESSION_UID", "SSH_AUTH_SOCK",
}

var popupWindowSwitchKeys = []string{
	"M-1", "M-2", "M-3", "M-4", "M-5",
	"M-6", "M-7", "M-8", "M-9", "M-0",
	"M-Left", "M-Right",
}

type PopupTarget struct {
	SessionName string
	Directory   string
	TaskID      string
	Env         map[string]string
	ClientEnv   []string
	//exhaustruct:optional
	ExistingServerOnly bool
}

type PopupHandoff struct {
	Executable   string
	PopupSocket  string
	OuterSocket  string
	OuterClient  string
	OuterSession string
	//exhaustruct:optional
	PopupClient string
}

func PopupSessionName(taskID string) string {
	return popupSessionPrefix + taskID
}

func DirPopupSessionName(dir string) string {
	canonical := CanonicalPopupDir(dir)
	sum := sha256.Sum256([]byte(canonical))

	return popupDirSessionPrefix + hex.EncodeToString(sum[:popupDirHashBytes])
}

func WindowPopupSessionName(outerSocket string, windowID string) string {
	return popupWinSessionPrefix + popupServerKey(outerSocket) + "-" +
		strings.TrimPrefix(windowID, "@")
}

func SessionPopupSessionName(outerSocket string, sessionID string) string {
	return popupSesSessionPrefix + popupServerKey(outerSocket) + "-" +
		strings.TrimPrefix(sessionID, "$")
}

func ScopedPopupSessionName(
	scope string,
	outerSocket string,
	windowID string,
	sessionID string,
	dir string,
) string {
	switch scope {
	case config.PopupScopeDirectory:
		return DirPopupSessionName(dir)
	case config.PopupScopeSession:
		if sessionID != "" {
			return SessionPopupSessionName(outerSocket, sessionID)
		}

		return DirPopupSessionName(dir)
	default:
		if windowID != "" {
			return WindowPopupSessionName(outerSocket, windowID)
		}

		return DirPopupSessionName(dir)
	}
}

func PopupClientHandoffOption(popupClient string) string {
	sum := sha256.Sum256([]byte(popupClient))

	return "@sesh_popup_handoff_" + hex.EncodeToString(sum[:popupDirHashBytes])
}

type PopupServer struct {
	server *gotmux.Server
}

func NewPopupServer(server *gotmux.Server) PopupServer {
	return PopupServer{server: server}
}

func (p PopupServer) PruneOrphaned(ctx context.Context, outer *gotmux.Server) error {
	if outer == nil || p.server == nil {
		return nil
	}

	outerRes, err := outer.Read(ctx, gotmux.ReadRequest{
		Sessions: gotmux.PresentValue(
			gotmux.QueryOptions{Filter: "", ExtraFields: nil},
		),
		Windows: gotmux.PresentValue(
			gotmux.QueryOptions{Filter: "", ExtraFields: nil},
		),
		Panes:                gotmux.UnavailableValue[gotmux.QueryOptions](),
		Clients:              gotmux.UnavailableValue[gotmux.QueryOptions](),
		ServerUserOptions:    nil,
		GlobalSessionOptions: nil,
	})
	if err != nil {
		return taskError("prune_task_popups", err)
	}

	popupRes, err := p.server.Read(ctx, gotmux.ReadRequest{
		Sessions: gotmux.PresentValue(
			gotmux.QueryOptions{Filter: "", ExtraFields: nil},
		),
		Windows:              gotmux.UnavailableValue[gotmux.QueryOptions](),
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

	liveWindows, liveSessions := liveOuterTargets(outerRes)
	serverKey := popupServerKey(outer.Endpoint().SocketPath)
	winPrefix := popupWinSessionPrefix + serverKey + "-"
	sesPrefix := popupSesSessionPrefix + serverKey + "-"

	for _, sess := range popupRes.Sessions {
		if sess.Attached == 0 &&
			isOrphanedPopupSession(sess.Name, winPrefix, sesPrefix, liveWindows, liveSessions) {
			_ = sess.Handle().Kill(ctx)
		}
	}

	return nil
}

func (p PopupServer) EnsureSession(
	ctx context.Context,
	cfg config.TasksConfig,
	record Record,
	size gotmux.Size,
) (gotmux.Session, error) {
	return p.EnsureSessionTarget(
		ctx,
		cfg,
		PopupTarget{
			SessionName: PopupSessionName(record.ID),
			Directory:   record.Directory,
			TaskID:      record.ID,
			Env:         Env(record),
			ClientEnv:   os.Environ(),
		},
		size,
		"",
		PopupHandoff{
			Executable:   "",
			PopupSocket:  cfg.PopupSocket,
			OuterSocket:  "",
			OuterClient:  "",
			OuterSession: "",
		},
	)
}

func (p PopupServer) EnsureSessionTarget(
	ctx context.Context,
	cfg config.TasksConfig,
	target PopupTarget,
	size gotmux.Size,
	clientTerm string,
	handoff PopupHandoff,
) (gotmux.Session, error) {
	serverOpts := []string{popupConfiguredOpt, popupHandoffConfiguredOpt}

	var (
		handoffClientOpt string
		handoffClientVal string
	)

	if handoff.PopupClient != "" && (handoff.OuterSocket != "" || handoff.OuterClient != "") {
		handoffClientOpt = PopupClientHandoffOption(handoff.PopupClient)
		handoffClientVal = handoff.OuterSocket + "\t" + handoff.OuterClient

		serverOpts = append(serverOpts, handoffClientOpt)
	}

	readRes, readErr := p.server.Read(ctx, gotmux.ReadRequest{
		Sessions: gotmux.PresentValue(gotmux.QueryOptions{
			Filter:      gotmux.Format("#{==:#{session_name}," + target.SessionName + "}"),
			ExtraFields: nil,
		}),
		Windows: gotmux.UnavailableValue[gotmux.QueryOptions](),
		Panes: gotmux.PresentValue(gotmux.QueryOptions{
			Filter: gotmux.Format(
				"#{&&:#{==:#{session_name}," + target.SessionName + "},#{&&:#{window_active},#{pane_active}}}",
			),
			ExtraFields: []string{"pane_in_mode"},
		}),
		Clients:              gotmux.UnavailableValue[gotmux.QueryOptions](),
		ServerUserOptions:    serverOpts,
		GlobalSessionOptions: nil,
	})

	existing, inMode, err := p.resolveOrCreateSession(
		ctx,
		target,
		size,
		clientTerm,
		readRes,
		readErr,
	)
	if err != nil {
		return gotmux.Session{}, err
	}

	if err := p.ensureConfiguration(
		ctx,
		cfg,
		handoff,
		readRes.ServerUserOptions,
		readErr == nil,
	); err != nil {
		return existing, taskError("configure_task_popup", err)
	}

	if handoffClientOpt != "" &&
		(readErr != nil || !popupServerOptionEquals(readRes.ServerUserOptions, handoffClientOpt, handoffClientVal)) {
		_ = p.server.Options().SetUser(ctx, handoffClientOpt, handoffClientVal)
	}

	// Clear copy-mode only when the active popup pane is actually in copy-mode.
	if inMode {
		p.cancelCopyMode(ctx, target.SessionName)
	}

	return existing, nil
}

func (p PopupServer) OpenRunWindow(
	ctx context.Context,
	popupSession gotmux.Session,
	record Record,
	name string,
	argv []string,
) error {
	windows, err := popupSession.Windows(ctx)
	if err != nil {
		return taskError("open_task_action", fmt.Errorf("list popup windows: %w", err))
	}

	var previous []gotmux.Window

	for _, link := range windows {
		info, err := link.Window().Info(ctx)
		if err != nil {
			return taskError("open_task_action", fmt.Errorf("inspect popup window: %w", err))
		}

		if info.Name == name {
			previous = append(previous, link.Window())
		}
	}

	shell, err := defaultShell(ctx, p.server)
	if err != nil {
		return taskError("open_task_action", err)
	}

	if _, err := popupSession.NewWindow(ctx, gotmux.NewWindowOptions{
		Name:    name,
		Dir:     record.Directory,
		Program: shellProgram(shell, argv),
		Env:     nil,
		TmuxEnv: Env(record),
		Index:   nil,
		Before:  false,
		After:   false,
		Select:  true,
	}); err != nil {
		return taskError("open_task_action", fmt.Errorf("open action window: %w", err))
	}

	for _, win := range previous {
		if err := win.Kill(ctx); err != nil && !errors.Is(err, gotmux.ErrNotFound) {
			return taskError("open_task_action", fmt.Errorf("close previous run: %w", err))
		}
	}

	return nil
}

func (p PopupServer) resolveOrCreateSession(
	ctx context.Context,
	target PopupTarget,
	size gotmux.Size,
	clientTerm string,
	readRes gotmux.ReadResult,
	readErr error,
) (gotmux.Session, bool, error) {
	if readErr != nil {
		if target.ExistingServerOnly || !errors.Is(readErr, gotmux.ErrNoServer) {
			return gotmux.Session{}, false, taskError("open_task_popup", readErr)
		}
	} else if len(readRes.Sessions) > 0 {
		return readRes.Sessions[0].Handle(), popupPaneInMode(readRes.Panes), nil
	}

	created, err := p.createSession(ctx, target, size, clientTerm)

	return created, false, err
}

func (p PopupServer) ensureConfiguration(
	ctx context.Context,
	cfg config.TasksConfig,
	handoff PopupHandoff,
	serverOpts map[string]gotmux.Value[string],
	haveRead bool,
) error {
	if cfg.PopupConfig != "" {
		return nil
	}

	if !haveRead || !popupServerOptionEquals(serverOpts, popupConfiguredOpt, "1") {
		if err := p.applyDefaults(ctx); err != nil {
			return err
		}
	}

	if handoff.Executable == "" {
		return nil
	}

	sig := popupHandoffSignature(handoff)
	if haveRead && popupServerOptionEquals(serverOpts, popupHandoffConfiguredOpt, sig) {
		return nil
	}

	return p.applyHandoff(ctx, handoff, sig)
}

func (p PopupServer) cancelCopyMode(ctx context.Context, sessionName string) {
	if cancelCmd, cmdErr := gotmux.NewCommand(
		"send-keys", "-t", sessionName, "-X", "cancel",
	); cmdErr == nil {
		_, _ = p.server.Run(ctx, cancelCmd)
	}
}

func (p PopupServer) createSession(
	ctx context.Context,
	target PopupTarget,
	size gotmux.Size,
	clientTerm string,
) (gotmux.Session, error) {
	tmuxEnv := map[string]string{
		"TERM":           ResolvePopupTerm(clientTerm),
		"TMUX_POPUP":     "1",
		"TMUX_POPUP_DIR": target.Directory,
	}

	// The picker daemon can start before the desktop session exports these, so take
	// them from the requesting client instead of this process.
	for _, assignment := range target.ClientEnv {
		key, value, ok := strings.Cut(assignment, "=")
		if ok && value != "" && slices.Contains(popupDesktopEnv, key) {
			tmuxEnv[key] = value
		}
	}

	maps.Copy(tmuxEnv, target.Env)

	startPolicy := gotmux.StartPolicyAllowStart
	if target.ExistingServerOnly {
		startPolicy = gotmux.StartPolicyExistingOnly
	}

	created, err := p.server.NewSession(ctx, gotmux.NewSessionOptions{
		Name:    target.SessionName,
		Dir:     target.Directory,
		Window:  "",
		Program: gotmux.Program{},
		Env:     nil,
		TmuxEnv: tmuxEnv,
		Size:    size,
		Start:   startPolicy,
		Group:   "",
	})
	if err != nil {
		return gotmux.Session{}, taskError("open_task_popup", err)
	}

	if target.TaskID != "" {
		if err := created.Options().SetUser(ctx, OptionTask, target.TaskID); err != nil {
			return created, taskError("open_task_popup", err)
		}
	}

	return created, nil
}

func (p PopupServer) applyDefaults(ctx context.Context) error {
	if configured, err := p.server.Options().Get(ctx, popupConfiguredOpt); err == nil {
		if value, ok := configured.Effective.Get(); ok && value == "1" {
			return nil
		}
	}

	if err := p.applyServerOptions(ctx); err != nil {
		return err
	}

	if err := p.applySessionOptions(ctx); err != nil {
		return err
	}

	if err := p.applyWindowAndCopyMode(ctx); err != nil {
		return err
	}

	if err := p.server.Options().SetUser(ctx, popupConfiguredOpt, "1"); err != nil {
		return fmt.Errorf("mark popup defaults applied: %w", err)
	}

	return nil
}

func (p PopupServer) applyServerOptions(ctx context.Context) error {
	serverOpts := p.server.Options()

	for _, setting := range []struct {
		name  string
		value string
	}{
		{"extended-keys", "always"},
		{"extended-keys-format", "csi-u"},
		{"set-clipboard", "on"},
		{"escape-time", "10"},
		{"focus-events", "on"},
	} {
		if err := serverOpts.Set(ctx, setting.name, setting.value); err != nil {
			return fmt.Errorf("set popup server option %s: %w", setting.name, err)
		}
	}

	for _, feature := range []string{
		"*:hyperlinks",
		"xterm-256color:RGB:extkeys:sync:cstyle:ccolour",
		"xterm-ghostty:RGB:extkeys:sync:cstyle:ccolour",
		"tmux-256color:RGB:cstyle:ccolour:sync",
	} {
		if err := serverOpts.SetWith(ctx, "terminal-features", gotmux.SetOptionOptions{
			Value:  gotmux.PresentValue(feature),
			Append: true,
		}); err != nil {
			return fmt.Errorf("append popup terminal-features: %w", err)
		}
	}

	for _, override := range []string{",xterm-256color:RGB", ",tmux-256color:RGB", ",*:hyperlinks"} {
		if err := serverOpts.SetWith(ctx, "terminal-overrides", gotmux.SetOptionOptions{
			Value:  gotmux.PresentValue(override),
			Append: true,
		}); err != nil {
			return fmt.Errorf("append popup terminal-overrides: %w", err)
		}
	}

	return nil
}

func (p PopupServer) applySessionOptions(ctx context.Context) error {
	options := p.server.GlobalSessionOptions()

	if err := options.SetStatus(ctx, gotmux.StatusOff); err != nil {
		return fmt.Errorf("hide popup status: %w", err)
	}

	if err := options.SetPrefix(ctx, gotmux.Key(popupNoPrefix)); err != nil {
		return fmt.Errorf("clear popup prefix: %w", err)
	}

	for _, setting := range []struct {
		name  string
		value string
	}{
		{"default-terminal", "tmux-256color"},
		{"status-interval", "0"},
		{"history-limit", "100000"},
		{"mouse", "on"},
		{"menu-style", "fg=#cdd6f4,bg=#000000"},
		{"menu-selected-style", "fg=#cdd6f4,bold,bg=#6c7086"},
		{"menu-border-style", "fg=#6c7086,bg=#000000"},
		{
			"update-environment",
			strings.Join(popupDesktopEnv, " "),
		},
	} {
		if err := options.Set(ctx, setting.name, setting.value); err != nil {
			return fmt.Errorf("set popup session option %s: %w", setting.name, err)
		}
	}

	return nil
}

func (p PopupServer) applyWindowAndCopyMode(ctx context.Context) error {
	winOpts := p.server.GlobalWindowOptions()
	for _, setting := range []struct {
		name  string
		value string
	}{
		{"allow-passthrough", "off"},
		{"mode-keys", "vi"},
	} {
		if err := winOpts.Set(ctx, setting.name, setting.value); err != nil {
			return fmt.Errorf("set popup window option %s: %w", setting.name, err)
		}
	}

	focusOutCmd, err := gotmux.NewCommand(
		"set-hook", "-g", "client-focus-out",
		"if -F '#{pane_in_mode}' { send-keys -X cancel }",
	)
	if err != nil {
		return fmt.Errorf("build popup focus-out hook: %w", err)
	}

	if _, err := p.server.Run(ctx, focusOutCmd); err != nil {
		return fmt.Errorf("set popup focus-out hook: %w", err)
	}

	copyCmd, err := gotmux.NewCommand("send-keys", "-X", "copy-selection-and-cancel")
	if err != nil {
		return fmt.Errorf("build popup copy command: %w", err)
	}

	copySeq, err := gotmux.Sequence(copyCmd)
	if err != nil {
		return fmt.Errorf("build popup copy sequence: %w", err)
	}

	selectPaneCmd, err := gotmux.NewCommand("select-pane")
	if err != nil {
		return fmt.Errorf("build popup select-pane command: %w", err)
	}

	cancelCmd, err := gotmux.NewCommand("send-keys", "-X", "cancel")
	if err != nil {
		return fmt.Errorf("build popup cancel command: %w", err)
	}

	cancelSeq, err := gotmux.Sequence(selectPaneCmd, cancelCmd)
	if err != nil {
		return fmt.Errorf("build popup cancel sequence: %w", err)
	}

	for _, binding := range []struct {
		table gotmux.KeyTable
		key   string
		seq   gotmux.CommandSequence
	}{
		{copyModeViTable, "Enter", copySeq},
		{copyModeViTable, "y", copySeq},
		{copyModeViTable, "MouseDragEnd1Pane", copySeq},
		{copyModeTable, "Enter", copySeq},
		{copyModeTable, "MouseDragEnd1Pane", copySeq},
		{copyModeViTable, "MouseDown1Pane", cancelSeq},
		{copyModeTable, "MouseDown1Pane", cancelSeq},
	} {
		if err := p.server.Bind(
			ctx,
			binding.table,
			gotmux.Key(binding.key),
			binding.seq,
			gotmux.BindOptions{Repeat: false, Note: "", ClearNote: false},
		); err != nil {
			return fmt.Errorf("bind popup %s %s: %w", binding.table, binding.key, err)
		}
	}

	return nil
}

func (p PopupServer) applyHandoff(
	ctx context.Context,
	handoff PopupHandoff,
	signature string,
) error {
	detach, err := gotmux.NewCommand("detach-client")
	if err != nil {
		return fmt.Errorf("build popup detach: %w", err)
	}

	detachSeq, err := gotmux.Sequence(detach)
	if err != nil {
		return fmt.Errorf("build popup detach: %w", err)
	}

	if err := p.server.Bind(
		ctx,
		rootKeyTable,
		gotmux.Key(popupDetachKey),
		detachSeq,
		gotmux.BindOptions{Repeat: false, Note: "", ClearNote: false},
	); err != nil {
		return fmt.Errorf("bind popup detach: %w", err)
	}

	if handoff.Executable == "" {
		return nil
	}

	if err := p.bindHandoffKey(ctx, handoff, popupPickerKey, false); err != nil {
		return err
	}

	for _, key := range popupWindowSwitchKeys {
		if err := p.bindHandoffKey(ctx, handoff, key, true); err != nil {
			return err
		}
	}

	if signature != "" {
		if err := p.server.Options().
			SetUser(ctx, popupHandoffConfiguredOpt, signature); err != nil {
			return fmt.Errorf("mark popup handoff applied: %w", err)
		}
	}

	return nil
}

func (p PopupServer) bindHandoffKey(
	ctx context.Context,
	handoff PopupHandoff,
	key string,
	reopen bool,
) error {
	args := []string{
		shellQuote(handoff.Executable),
		"task",
		"popup-handoff",
		"--key",
		shellQuote(key),
		"--popup-client",
		`"#{client_name}"`,
	}
	if handoff.OuterSocket != "" {
		args = append(args, "--socket", shellQuote(handoff.OuterSocket))
	}

	if handoff.PopupSocket != "" {
		args = append(args, "--popup-socket", shellQuote(handoff.PopupSocket))
	}

	if reopen {
		args = append(args, "--reopen")
	}

	runCmd, err := gotmux.NewCommand("run-shell", "-b", strings.Join(args, " "))
	if err != nil {
		return fmt.Errorf("build popup handoff %s: %w", key, err)
	}

	seq, err := gotmux.Sequence(runCmd)
	if err != nil {
		return fmt.Errorf("build popup handoff sequence %s: %w", key, err)
	}

	if err := p.server.Bind(
		ctx,
		rootKeyTable,
		gotmux.Key(key),
		seq,
		gotmux.BindOptions{Repeat: false, Note: "", ClearNote: false},
	); err != nil {
		return fmt.Errorf("bind popup handoff %s: %w", key, err)
	}

	return nil
}

func CanonicalPopupDir(dir string) string {
	if dir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dir = home
		} else {
			dir = "."
		}
	}

	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}

	if abs, err := filepath.Abs(dir); err == nil && abs != "" {
		return filepath.Clean(abs)
	}

	return filepath.Clean(dir)
}

func ResolvePopupTerm(clientTerm string) string {
	term := strings.TrimSpace(clientTerm)
	if term == "" || strings.HasPrefix(term, "tmux") || strings.HasPrefix(term, "screen") {
		return popupDefaultTerm
	}

	return term
}

func liveOuterTargets(outerRes gotmux.ReadResult) (map[string]bool, map[string]bool) {
	liveWindows := make(map[string]bool, len(outerRes.Windows))
	for _, win := range outerRes.Windows {
		liveWindows[string(win.ID)] = true
	}

	liveSessions := make(map[string]bool, len(outerRes.Sessions))
	for _, sess := range outerRes.Sessions {
		liveSessions[string(sess.ID)] = true
	}

	return liveWindows, liveSessions
}

func isOrphanedPopupSession(
	name string,
	winPrefix string,
	sesPrefix string,
	liveWindows map[string]bool,
	liveSessions map[string]bool,
) bool {
	if suffix, ok := strings.CutPrefix(name, winPrefix); ok {
		return !liveWindows["@"+suffix]
	}

	if suffix, ok := strings.CutPrefix(name, sesPrefix); ok {
		return !liveSessions["$"+suffix]
	}

	return false
}

func popupServerKey(outerSocket string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(outerSocket)))

	return hex.EncodeToString(sum[:popupDirHashBytes])
}

func popupHandoffSignature(handoff PopupHandoff) string {
	return handoff.Executable + "\t" + handoff.PopupSocket + "\t" + handoff.OuterSocket
}

func popupServerOptionEquals(
	opts map[string]gotmux.Value[string],
	name string,
	want string,
) bool {
	val, ok := opts[name]
	if !ok {
		return false
	}

	got, present := val.Get()

	return present && got == want
}

func popupPaneInMode(panes []gotmux.PaneInfo) bool {
	for _, pane := range panes {
		if raw, ok := pane.Raw("pane_in_mode"); ok && strings.TrimSpace(string(raw)) == "1" {
			return true
		}
	}

	return false
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
