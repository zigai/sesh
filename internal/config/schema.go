package config

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/zigai/sesh/internal/logging"
)

const (
	DefaultSeshFormat          = "{source_prefix}{session_name}{right}{session_agent_context}"
	DefaultAgentsSessionFormat = "{source_prefix}{session_name}"
	DefaultAgentsAgentFormat   = "{tree}{status_glyph} {status_age:<7}   {agent_cwd_name:<23.23}  " +
		"{agent_session}{right}" +
		"{harness:<6.6}   {agent_git_label:<6.22} {agent_git_added:<5} " +
		"{agent_git_deleted:<5} {agent_git_ahead:<2} {agent_git_behind:<2}"
	DefaultInboxGroupFormat = "{session_name}"
	DefaultInboxAgentFormat = "{tree}{status_glyph} {status_age:<7}   {agent_project_name:<16.16}  " +
		"{agent_session}{right}" +
		"{harness:<6.6}   {agent_git_label:<6.22} {agent_git_added:<5} " +
		"{agent_git_deleted:<5} {agent_git_ahead:<2} {agent_git_behind:<2} {agent_pr:<10} {evidence:<5} {host}"
	defaultDirectorySuggestions  = 5
	defaultAutosaveInterval      = "3m"
	defaultSnapshotRetentionDays = 14
	defaultMaxParallelConnects   = 4
	defaultBackoffFactor         = 2.0
	shortHexLength               = 3
	fullHexLength                = 6
	yiqDivisor                   = 1000
	yiqThreshold                 = 100
)

var (
	errHookArgsMustBeArray     = errors.New("hook args must be an array")
	errHookArgsMustBeStrings   = errors.New("hook args must be strings")
	errHookCommandMustBeString = errors.New("hook command must be a string")
	errHookTimeoutMustBeString = errors.New("hook timeout must be a string")
	errHookCommandInvalidType  = errors.New("hook command must be a string or table")
	errUnknownField            = errors.New("unknown field")
	errExpectedArray           = errors.New("expected array")
	errUnknownHookField        = errors.New("unknown hook field")
)

var DefaultProcessEnvironment = []string{
	"PATH",
	"VIRTUAL_ENV",
	"CONDA_PREFIX",
	"CONDA_DEFAULT_ENV",
	"PYTHONPATH",
	"NODE_PATH",
}

type Config struct {
	source        Source
	Theme         ThemeConfig         `toml:"theme"`
	Keys          KeyConfig           `toml:"keys"`
	Popup         PopupConfig         `toml:"popup"`
	Display       DisplayConfig       `toml:"display"`
	Paths         PathConfig          `toml:"paths"`
	Settings      SettingsConfig      `toml:"settings"`
	Autosave      AutosaveConfig      `toml:"autosave"`
	Snapshot      SnapshotConfig      `toml:"snapshot"`
	Hooks         HookConfig          `toml:"hooks"`
	AgentSessions AgentSessionsConfig `toml:"agent_sessions"`
	AgentStatus   AgentStatusConfig   `toml:"agent_status"`
	Remote        RemoteConfig        `toml:"remote"`
	Actions       ActionsConfig       `toml:"actions"`
	Projects      ProjectsConfig      `toml:"projects"`
	Tasks         TasksConfig         `toml:"tasks"`
	Inbox         InboxConfig         `toml:"inbox"`
	Menu          MenuConfig          `toml:"menu"`
	Merge         MergeConfig         `toml:"merge"`
	Finish        FinishConfig        `toml:"finish"`
}

type ActionsConfig map[string]map[string]ActionConfig

type ActionConfig struct {
	Confirm     *bool `toml:"confirm"`
	AllowRemote *bool `toml:"allow_remote"`
}

type PopupConfig struct {
	SeshWidth    string `toml:"sesh_width"`
	SeshHeight   string `toml:"sesh_height"`
	AgentsWidth  string `toml:"agents_width"`
	AgentsHeight string `toml:"agents_height"`
}

type DisplayConfig struct {
	SeshFormat          string        `toml:"sesh_format"`
	AgentsSessionFormat string        `toml:"agents_session_format"`
	AgentsAgentFormat   string        `toml:"agents_agent_format"`
	InboxGroupFormat    string        `toml:"inbox_group_format"`
	InboxAgentFormat    string        `toml:"inbox_agent_format"`
	ColumnPriority      []string      `toml:"column_priority,omitempty"`
	Fields              FieldCommands `toml:"fields,omitempty"`
}

type AgentStatusThemeConfig struct {
	Running     string `toml:"running"`
	Waiting     string `toml:"waiting"`
	Failed      string `toml:"failed"`
	Interrupted string `toml:"interrupted"`
	Idle        string `toml:"idle"`
}

type ThemeConfig struct {
	Preset      string                  `toml:"preset"`
	Primary     string                  `toml:"primary"`
	Secondary   string                  `toml:"secondary"`
	Muted       string                  `toml:"muted"`
	Error       string                  `toml:"error"`
	Warning     string                  `toml:"warning"`
	Success     string                  `toml:"success"`
	Border      string                  `toml:"border"`
	Selected    string                  `toml:"selected"`
	Background  string                  `toml:"background"`
	Foreground  string                  `toml:"foreground"`
	AgentStatus *AgentStatusThemeConfig `toml:"agent_status,omitempty"`
}

type KeyConfig struct {
	Bind          []KeyBindConfig   `toml:"bind"`
	Help          string            `toml:"help"`
	CycleMode     string            `toml:"cycle_mode"`
	AgentSort     string            `toml:"agent_sort"`
	InboxGroup    string            `toml:"inbox_group"`
	Menu          string            `toml:"menu"`
	PageUp        string            `toml:"page_up"`
	PageDown      string            `toml:"page_down"`
	Top           string            `toml:"top"`
	Bottom        string            `toml:"bottom"`
	SessionPrefix string            `toml:"session_prefix"`
	AgentKeys     string            `toml:"agent_keys"`
	Sessions      map[string]string `toml:"sessions"`
}

type KeyBindConfig struct {
	Key    string         `toml:"key"`
	Action string         `toml:"action"`
	In     string         `toml:"in"`
	Table  string         `toml:"table"`
	Params map[string]any `toml:"params"`
}

type PathConfig struct {
	DataDir string `toml:"data_dir"`
	LogFile string `toml:"log_file"`
}

type SettingsConfig struct {
	ShowFooter                   bool     `toml:"show_footer"`
	DirectorySuggestions         int      `toml:"directory_suggestions"`
	DefaultSessionPathSuggestion string   `toml:"default_session_path_suggestion"`
	DisplayModes                 []string `toml:"display_modes"`
	LogLevel                     string   `toml:"log_level"`
	LogMaxBytes                  int64    `toml:"log_max_bytes"`
	LogBackups                   int      `toml:"log_backups"`
	ShortcutStyle                string   `toml:"shortcut_style"`
	SessionKeyAction             string   `toml:"session_key_action"`
}

type AutosaveConfig struct {
	Enabled            bool   `toml:"enabled"`
	Interval           string `toml:"interval"`
	RestoreLastOnStart bool   `toml:"restore_last_on_start"`
}

type SnapshotConfig struct {
	RetentionDays      int      `toml:"retention_days"`
	MaxCount           int      `toml:"max_count"`
	MaxBytes           int64    `toml:"max_bytes"`
	ProcessEnvironment []string `toml:"process_environment"`
}

type AgentSessionsConfig struct {
	PopupSort              string             `toml:"popup_sort"`
	SessionOrder           []SessionOrderRule `toml:"session_order"`
	PopupShowEmptySessions bool               `toml:"popup_show_empty_sessions"`
	Enabled                bool               `toml:"enabled"`
	PopupCounts            bool               `toml:"popup_counts"`
	RefreshInterval        string             `toml:"refresh_interval"`
	StatusStyle            string             `toml:"status_style,omitempty"`
	StatusTimeFormat       string             `toml:"status_time_format,omitempty"`
}

type AgentStatusConfig struct {
	Enabled                  bool    `toml:"enabled"`
	StorePath                string  `toml:"store_path,omitempty"`
	TmuxBinary               string  `toml:"tmux_binary,omitempty"`
	StyleWaiting             string  `toml:"style_waiting,omitempty"`
	StyleFailed              string  `toml:"style_failed,omitempty"`
	StyleUnread              string  `toml:"style_unread,omitempty"`
	SetWindowStatusStyle     bool    `toml:"set_window_status_style"`
	SetWindowStatusBellStyle bool    `toml:"set_window_status_bell_style"`
	ActiveBypass             bool    `toml:"active_bypass"`
	ClearFailedOnVisit       bool    `toml:"clear_failed_on_visit"`
	InitialBackoff           string  `toml:"initial_backoff"`
	MaxBackoff               string  `toml:"max_backoff"`
	BackoffFactor            float64 `toml:"backoff_factor"`
	ClearOnShutdown          bool    `toml:"clear_on_shutdown"`
	Quiet                    bool    `toml:"quiet"`
}

type RemoteConfig struct {
	Enabled             bool                     `toml:"enabled"`
	SSHPath             string                   `toml:"ssh_path"`
	TmuxPollInterval    string                   `toml:"tmux_poll_interval"`
	ConnectTimeout      string                   `toml:"connect_timeout"`
	ActionTimeout       string                   `toml:"action_timeout"`
	HeartbeatInterval   string                   `toml:"heartbeat_interval"`
	StaleAfter          string                   `toml:"stale_after"`
	HideAfter           string                   `toml:"hide_after"`
	MaxParallelConnects int                      `toml:"max_parallel_connects"`
	Connections         []RemoteConnectionConfig `toml:"connections"`
	EnableReverseBridge bool                     `toml:"enable_reverse_bridge"`
	ReturnToOrigin      bool                     `toml:"return_to_origin"`
}

type RemoteConnectionConfig struct {
	ID         string `toml:"id"`
	Label      string `toml:"label"`
	Host       string `toml:"host"`
	SeshPath   string `toml:"sesh_path"`
	TmuxSocket string `toml:"tmux_socket"`
}

type HookConfig struct {
	Timeout           string        `toml:"timeout"`
	SessionSwitchPre  []HookCommand `toml:"session_switch_pre"`
	SessionSwitchPost []HookCommand `toml:"session_switch_post"`
	SessionAttachPre  []HookCommand `toml:"session_attach_pre"`
	SessionAttachPost []HookCommand `toml:"session_attach_post"`
	TmuxStartupPost   []HookCommand `toml:"tmux_startup_post"`
}

type HookCommand struct {
	ShellCommand string   `toml:"-"`
	Command      string   `toml:"command,omitempty"`
	Args         []string `toml:"args,omitempty"`
	Timeout      string   `toml:"timeout,omitempty"`
}

func FilterProcessEnvironmentKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(keys))

	var filtered []string

	for _, k := range keys {
		if k == "TMUX" || k == "TMUX_PANE" {
			continue
		}

		if seen[k] {
			continue
		}

		seen[k] = true
		filtered = append(filtered, k)
	}

	return filtered
}

func (c *Config) Source() Source {
	return c.source
}

func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}

	cp := *c
	cp.Settings.DisplayModes = slices.Clone(c.Settings.DisplayModes)
	cp.Display.ColumnPriority = slices.Clone(c.Display.ColumnPriority)
	cp.Display.Fields = c.Display.Fields.Clone()
	cp.Snapshot.ProcessEnvironment = slices.Clone(c.Snapshot.ProcessEnvironment)

	cp.Hooks.SessionSwitchPre = cloneHookCommands(c.Hooks.SessionSwitchPre)
	cp.Hooks.SessionSwitchPost = cloneHookCommands(c.Hooks.SessionSwitchPost)
	cp.Hooks.SessionAttachPre = cloneHookCommands(c.Hooks.SessionAttachPre)
	cp.Hooks.SessionAttachPost = cloneHookCommands(c.Hooks.SessionAttachPost)
	cp.Hooks.TmuxStartupPost = cloneHookCommands(c.Hooks.TmuxStartupPost)

	cp.AgentSessions.SessionOrder = slices.Clone(c.AgentSessions.SessionOrder)
	cp.Remote.Connections = slices.Clone(c.Remote.Connections)
	cp.Actions = c.Actions.Clone()
	cp.Projects = c.Projects.Clone()
	cp.Tasks = c.Tasks.Clone()
	cp.Inbox = c.Inbox.Clone()
	cp.Menu = c.Menu.Clone()
	cp.Merge = MergeConfig{Check: slices.Clone(c.Merge.Check)}
	cp.Finish = FinishConfig{Run: slices.Clone(c.Finish.Run)}
	cp.Keys.Bind = cloneKeyBinds(c.Keys.Bind)

	if c.Theme.AgentStatus != nil {
		cloned := *c.Theme.AgentStatus
		cp.Theme.AgentStatus = &cloned
	}

	return &cp
}

func (a ActionsConfig) Clone() ActionsConfig {
	if a == nil {
		return nil
	}

	cloned := make(ActionsConfig, len(a))
	for group, verbs := range a {
		cloned[group] = maps.Clone(verbs)
	}

	return cloned
}

func (r RemoteConnectionConfig) ResolvedSeshPath() string {
	if r.SeshPath != "" {
		return r.SeshPath
	}

	return "sesh"
}

func (h *HookConfig) UnmarshalTOML(data []byte) error {
	var raw map[string]any

	d := toml.NewDecoder(bytes.NewReader(data))
	if err := d.Decode(&raw); err != nil {
		return fmt.Errorf("decode hooks: %w", err)
	}

	for k, v := range raw {
		if err := h.setHookField(k, v); err != nil {
			return err
		}
	}

	return nil
}

func DefaultConfig() *Config {
	return &Config{
		source: Source{Path: "", WithoutConfig: false, Input: ""},
		Theme:  DefaultThemeConfig(),
		Keys: KeyConfig{
			Bind:          nil,
			Help:          "?",
			CycleMode:     "ctrl+f",
			AgentSort:     "ctrl+s",
			InboxGroup:    "ctrl+g",
			Menu:          "alt+m",
			PageUp:        "pgup",
			PageDown:      "pgdown",
			Top:           "home",
			Bottom:        "end",
			SessionPrefix: "tab",
			AgentKeys:     "asdfghjklqwertyuiopzxcvbnm",
			Sessions:      nil,
		},
		Popup: PopupConfig{
			SeshWidth:    "40%",
			SeshHeight:   "45%",
			AgentsWidth:  "40%",
			AgentsHeight: "80%",
		},
		Display: DisplayConfig{
			SeshFormat:          DefaultSeshFormat,
			AgentsSessionFormat: DefaultAgentsSessionFormat,
			AgentsAgentFormat:   DefaultAgentsAgentFormat,
			InboxGroupFormat:    DefaultInboxGroupFormat,
			InboxAgentFormat:    DefaultInboxAgentFormat,
			ColumnPriority:      nil,
			Fields:              nil,
		},
		Paths: PathConfig{
			DataDir: "",
			LogFile: "",
		},
		Settings: SettingsConfig{
			ShowFooter:                   true,
			DirectorySuggestions:         defaultDirectorySuggestions,
			DefaultSessionPathSuggestion: "~/Projects/{session}",
			DisplayModes:                 []string{"sesh", "agents", "inbox"},
			LogLevel:                     "info",
			LogMaxBytes:                  logging.DefaultRotationPolicy().MaxBytes,
			LogBackups:                   logging.DefaultRotationPolicy().BackupCount,
			ShortcutStyle:                "none",
			SessionKeyAction:             "focus",
		},
		Autosave: AutosaveConfig{
			Enabled:            true,
			Interval:           defaultAutosaveInterval,
			RestoreLastOnStart: true,
		},
		Snapshot: SnapshotConfig{
			RetentionDays:      defaultSnapshotRetentionDays,
			MaxCount:           0,
			MaxBytes:           0,
			ProcessEnvironment: slices.Clone(DefaultProcessEnvironment),
		},
		Hooks: HookConfig{
			Timeout:           "30s",
			SessionSwitchPre:  nil,
			SessionSwitchPost: nil,
			SessionAttachPre:  nil,
			SessionAttachPost: nil,
			TmuxStartupPost:   nil,
		},
		AgentSessions: AgentSessionsConfig{
			PopupSort:              "position",
			SessionOrder:           nil,
			PopupShowEmptySessions: true,
			Enabled:                true,
			PopupCounts:            false,
			RefreshInterval:        defaultAgentSessionsRefreshInterval.String(),
			StatusStyle:            "glyph",
			StatusTimeFormat:       "relative-seconds",
		},
		Remote: RemoteConfig{
			Enabled:             false,
			SSHPath:             "ssh",
			TmuxPollInterval:    "1s",
			ConnectTimeout:      "5s",
			ActionTimeout:       "2m",
			HeartbeatInterval:   "10s",
			StaleAfter:          "30s",
			HideAfter:           "10m",
			MaxParallelConnects: defaultMaxParallelConnects,
			Connections:         []RemoteConnectionConfig{},
			EnableReverseBridge: true,
			ReturnToOrigin:      true,
		},
		Actions:  nil,
		Projects: DefaultProjectsConfig(),
		Tasks:    DefaultTasksConfig(),
		Inbox:    DefaultInboxConfig(),
		Menu:     DefaultMenuConfig(),
		Merge:    MergeConfig{Check: nil},
		Finish:   FinishConfig{Run: nil},
		AgentStatus: AgentStatusConfig{
			Enabled:                  true,
			StorePath:                "",
			TmuxBinary:               "tmux",
			StyleWaiting:             "fg=#1e1e2e,bg=#ffdd57,bold",
			StyleFailed:              "fg=#1e1e2e,bg=#ff5555,bold",
			StyleUnread:              "fg=#1e1e2e,bg=#6c7086,bold",
			SetWindowStatusStyle:     true,
			SetWindowStatusBellStyle: true,
			ActiveBypass:             true,
			ClearFailedOnVisit:       true,
			InitialBackoff:           "500ms",
			MaxBackoff:               "5s",
			BackoffFactor:            defaultBackoffFactor,
			ClearOnShutdown:          true,
			Quiet:                    false,
		},
	}
}

func (s SettingsConfig) NormalizedShortcutStyle() string {
	switch style := strings.ToLower(strings.TrimSpace(s.ShortcutStyle)); style {
	case "indent", "right":
		return style
	default:
		return "none"
	}
}

func (c AgentSessionsConfig) NormalizedStatusTimeFormat() string {
	if c.StatusTimeFormat != "" {
		return NormalizeStatusTimeFormat(c.StatusTimeFormat)
	}

	return "relative-seconds"
}

func (c *Config) ResolvedAgentStatusColors() AgentStatusThemeConfig {
	if c == nil {
		return defaultStatusColors(DefaultThemeConfig())
	}

	colors := defaultStatusColors(c.Theme)
	applyThemeStatusColors(&colors, c.Theme.AgentStatus)

	return colors
}

func (c *Config) ResolvedPalette() map[string]string {
	if c == nil {
		return DefaultConfig().ResolvedPalette()
	}

	statusCfg := c.AgentStatus
	colors := c.ResolvedAgentStatusColors()

	return map[string]string{
		"waiting": resolveStatusStyle(
			statusCfg.StyleWaiting,
			colors.Waiting,
			"fg=#1e1e2e,bg=#ffdd57,bold",
		),
		"failed": resolveStatusStyle(
			statusCfg.StyleFailed,
			colors.Failed,
			"fg=#1e1e2e,bg=#ff5555,bold",
		),
		"unread": resolveStatusStyle(
			statusCfg.StyleUnread,
			colors.Idle,
			"fg=#1e1e2e,bg=#6c7086,bold",
		),
	}
}

func SynthesizeTmuxStyle(color string) string {
	color = strings.TrimSpace(color)
	if color == "" || strings.EqualFold(color, "default") {
		return "bold"
	}

	if strings.HasPrefix(color, "#") &&
		(len(color) == shortHexLength+1 || len(color) == fullHexLength+1) {
		contrast := ContrastForeground(color)
		return fmt.Sprintf("fg=%s,bg=%s,bold", contrast, color)
	}

	return fmt.Sprintf("fg=black,bg=%s,bold", color)
}

func ContrastForeground(hexColor string) string {
	hexColor = strings.TrimPrefix(hexColor, "#")
	if len(hexColor) == shortHexLength {
		hexColor = string(
			[]byte{hexColor[0], hexColor[0], hexColor[1], hexColor[1], hexColor[2], hexColor[2]},
		)
	}

	if len(hexColor) != fullHexLength {
		return "#ffffff"
	}

	r, err := strconv.ParseUint(hexColor[0:2], 16, 8)
	if err != nil {
		return "#ffffff"
	}

	g, err := strconv.ParseUint(hexColor[2:4], 16, 8)
	if err != nil {
		return "#ffffff"
	}

	b, err := strconv.ParseUint(hexColor[4:6], 16, 8)
	if err != nil {
		return "#ffffff"
	}

	yiq := (r*299 + g*587 + b*114) / yiqDivisor
	if yiq >= yiqThreshold {
		return "#1e1e2e"
	}

	return "#ffffff"
}

func resolveStatusStyle(configured string, customColor string, fallback string) string {
	if customColor != "" && (configured == "" || configured == fallback) {
		return SynthesizeTmuxStyle(customColor)
	}

	if configured == "" {
		return fallback
	}

	return configured
}

func defaultStatusColors(theme ThemeConfig) AgentStatusThemeConfig {
	return AgentStatusThemeConfig{
		Running:     theme.Success,
		Waiting:     theme.Secondary,
		Failed:      theme.Error,
		Interrupted: theme.Warning,
		Idle:        theme.Muted,
	}
}

func applyThemeStatusColors(target *AgentStatusThemeConfig, source *AgentStatusThemeConfig) {
	if source == nil {
		return
	}

	if source.Running != "" {
		target.Running = source.Running
	}

	if source.Waiting != "" {
		target.Waiting = source.Waiting
	}

	if source.Failed != "" {
		target.Failed = source.Failed
	}

	if source.Interrupted != "" {
		target.Interrupted = source.Interrupted
	}

	if source.Idle != "" {
		target.Idle = source.Idle
	}
}

func (h *HookConfig) setHookField(k string, v any) error {
	if k == "timeout" {
		s, ok := v.(string)
		if !ok {
			return errHookTimeoutMustBeString
		}

		h.Timeout = s

		return nil
	}

	return h.setHookListField(k, v)
}

func (h *HookConfig) setHookListField(k string, v any) error {
	switch k {
	case "session_switch_pre",
		"session_switch_post",
		"session_attach_pre",
		"session_attach_post",
		"tmux_startup_post":
		cmds, err := parseHookCommands(v)
		if err != nil {
			return err
		}

		switch k {
		case "session_switch_pre":
			h.SessionSwitchPre = cmds
		case "session_switch_post":
			h.SessionSwitchPost = cmds
		case "session_attach_pre":
			h.SessionAttachPre = cmds
		case "session_attach_post":
			h.SessionAttachPost = cmds
		case "tmux_startup_post":
			h.TmuxStartupPost = cmds
		}

		return nil
	default:
		return fmt.Errorf("%w: %s", errUnknownField, k)
	}
}

func parseHookCommands(raw any) ([]HookCommand, error) {
	list, ok := raw.([]any)
	if !ok {
		return nil, errExpectedArray
	}

	res := make([]HookCommand, 0, len(list))

	for _, item := range list {
		cmd, err := parseHookCommand(item)
		if err != nil {
			return nil, err
		}

		res = append(res, cmd)
	}

	return res, nil
}

func parseHookCommand(item any) (HookCommand, error) {
	switch v := item.(type) {
	case string:
		return HookCommand{
			ShellCommand: v,
			Command:      "",
			Args:         nil,
			Timeout:      "",
		}, nil
	case map[string]any:
		return parseHookCommandTable(v)
	default:
		return HookCommand{
			ShellCommand: "",
			Command:      "",
			Args:         nil,
			Timeout:      "",
		}, errHookCommandInvalidType
	}
}

func parseHookCommandTable(v map[string]any) (HookCommand, error) {
	var cmd HookCommand

	for propKey, propVal := range v {
		switch propKey {
		case "command":
			s, ok := propVal.(string)
			if !ok {
				return cmd, errHookCommandMustBeString
			}

			cmd.Command = s
		case "args":
			arr, ok := propVal.([]any)
			if !ok {
				return cmd, errHookArgsMustBeArray
			}

			args := make([]string, len(arr))
			for i, a := range arr {
				s, ok := a.(string)
				if !ok {
					return cmd, errHookArgsMustBeStrings
				}

				args[i] = s
			}

			cmd.Args = args
		case "timeout":
			s, ok := propVal.(string)
			if !ok {
				return cmd, errHookTimeoutMustBeString
			}

			cmd.Timeout = s
		default:
			return cmd, fmt.Errorf("%w: %s", errUnknownHookField, propKey)
		}
	}

	return cmd, nil
}

func cloneHookCommands(cmds []HookCommand) []HookCommand {
	if cmds == nil {
		return nil
	}

	out := make([]HookCommand, len(cmds))
	for i, cmd := range cmds {
		out[i] = HookCommand{
			ShellCommand: cmd.ShellCommand,
			Command:      cmd.Command,
			Args:         slices.Clone(cmd.Args),
			Timeout:      cmd.Timeout,
		}
	}

	return out
}

func cloneKeyBinds(binds []KeyBindConfig) []KeyBindConfig {
	if binds == nil {
		return nil
	}

	cloned := make([]KeyBindConfig, len(binds))
	for index, bind := range binds {
		bind.Params = maps.Clone(bind.Params)
		cloned[index] = bind
	}

	return cloned
}
