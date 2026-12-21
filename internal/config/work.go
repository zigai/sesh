package config

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zigai/aht/v2/pkg/harness"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	HarnessTab = "tab"

	DefaultPopupSocket = "sesh-popup"

	PopupScopeWindow    = "window"
	PopupScopeSession   = "session"
	PopupScopeDirectory = "directory"
	DefaultPopupScope   = PopupScopeWindow
)

var (
	errProjectPathInvalid = errors.New("must be an absolute path or start with ~/")
	errOverrideKey        = errors.New(
		"must be a project directory name, an absolute path, or start with ~/",
	)
	errPopupSocketInvalid = errors.New(
		"tasks.popup_socket must be a tmux socket name without slashes or spaces",
	)
	errPopupConfigInvalid = errors.New(
		"tasks.popup_config must be empty, an absolute path, or start with ~/",
	)
	errPopupScopeInvalid = errors.New(
		"tasks.popup_scope must be window, session, or directory",
	)
	errHarnessNameInvalid   = errors.New("harness names may only contain a-z, 0-9, _ and -")
	errHarnessNameReserved  = errors.New("harness name is reserved")
	errHarnessNameDuplicate = errors.New("duplicate harness name")
	errHarnessCommandEmpty  = errors.New(
		"harness needs a command unless it names a harness AHT supports",
	)
)

type ProjectsConfig struct {
	Roots     []string                 `toml:"roots"`
	Extra     []string                 `toml:"extra"`
	Overrides map[string]ProjectConfig `toml:"overrides"`
}

type TasksConfig struct {
	Panes       []TaskPaneConfig   `toml:"panes"`
	Layouts     []TaskLayoutConfig `toml:"layouts"`
	PopupSocket string             `toml:"popup_socket"`
	PopupConfig string             `toml:"popup_config"`
	PopupScope  string             `toml:"popup_scope"`
	// Harness entries are offered in order; without them, every supported harness installed on the
	// host is offered.
	Harness       []HarnessConfig `toml:"harness"`
	WakeOnRestore string          `toml:"wake_on_restore"`
	ShowFooter    bool            `toml:"show_footer"`
}

type HarnessConfig struct {
	Name string `toml:"name"`
	// Command may be left out for a harness AHT supports, to run its installed executable.
	Command    []string `toml:"command"`
	PromptArgs []string `toml:"prompt_args"`
}

func DefaultProjectsConfig() ProjectsConfig {
	return ProjectsConfig{Roots: []string{"~/Projects"}, Extra: nil, Overrides: nil}
}

func DefaultTasksConfig() TasksConfig {
	return TasksConfig{
		Panes: []TaskPaneConfig{
			{Name: "editor", Command: []string{"nvim"}, Dir: "", Restart: false},
		},
		Layouts:       nil,
		PopupSocket:   DefaultPopupSocket,
		PopupConfig:   "",
		PopupScope:    DefaultPopupScope,
		Harness:       nil,
		WakeOnRestore: WakeOnRestorePrevious,
		ShowFooter:    true,
	}
}

func (p ProjectsConfig) Clone() ProjectsConfig {
	return ProjectsConfig{
		Roots:     slices.Clone(p.Roots),
		Extra:     slices.Clone(p.Extra),
		Overrides: cloneProjects(p.Overrides),
	}
}

func (t TasksConfig) Clone() TasksConfig {
	harnesses := make([]HarnessConfig, 0, len(t.Harness))
	for _, entry := range t.Harness {
		harnesses = append(
			harnesses,
			HarnessConfig{
				Name:       entry.Name,
				Command:    slices.Clone(entry.Command),
				PromptArgs: slices.Clone(entry.PromptArgs),
			},
		)
	}

	if t.Harness == nil {
		harnesses = nil
	}

	return TasksConfig{
		Panes: cloneTaskPanes(
			t.Panes,
		),
		Layouts:       cloneTaskLayouts(t.Layouts),
		PopupSocket:   t.PopupSocket,
		PopupConfig:   t.PopupConfig,
		PopupScope:    t.PopupScope,
		Harness:       harnesses,
		WakeOnRestore: t.WakeOnRestore,
		ShowFooter:    t.ShowFooter,
	}
}

func ValidateProjectsConfig(projects ProjectsConfig) error {
	for _, list := range []struct {
		name  string
		paths []string
	}{{"projects.roots", projects.Roots}, {"projects.extra", projects.Extra}} {
		for _, path := range list.paths {
			if !configPath(path) {
				return fmt.Errorf("invalid %s: %w", list.name, errProjectPathInvalid)
			}
		}
	}

	seenPaths := make(map[string]string, len(projects.Overrides))

	for _, key := range slices.Sorted(maps.Keys(projects.Overrides)) {
		if strings.Contains(key, "/") && !projectPathKey(key) || containsControlCharacter(key) {
			return fmt.Errorf("invalid projects.overrides key %q: %w", key, errOverrideKey)
		}

		if projectPathKey(key) {
			resolved := resolvedProjectKeyPath(key)
			if previous, exists := seenPaths[resolved]; exists {
				return fmt.Errorf(
					"ambiguous projects.overrides keys %q and %q: %w",
					previous,
					key,
					errOverrideKey,
				)
			}

			seenPaths[resolved] = key
		}
	}

	return nil
}

func ValidateTasksConfig(tasks TasksConfig) error {
	socket := tasks.PopupSocket
	if socket == "" || strings.ContainsAny(socket, "/ \t\n") || containsControlCharacter(socket) {
		return errPopupSocketInvalid
	}

	if tasks.PopupConfig != "" && !configPath(tasks.PopupConfig) {
		return errPopupConfigInvalid
	}

	if !validPopupScope(tasks.PopupScope) {
		return errPopupScopeInvalid
	}

	if _, err := ParseWakeOnRestore(tasks.WakeOnRestore); err != nil {
		return err
	}

	seen := make(map[string]bool, len(tasks.Harness))

	for _, entry := range tasks.Harness {
		if err := validateHarness(entry); err != nil {
			return fmt.Errorf("invalid tasks.harness %q: %w", entry.Name, err)
		}

		if seen[entry.Name] {
			return fmt.Errorf("invalid tasks.harness %q: %w", entry.Name, errHarnessNameDuplicate)
		}

		seen[entry.Name] = true
	}

	return nil
}

func ValidHarnessName(name string) bool {
	if name == "" {
		return false
	}

	for _, character := range name {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') &&
			character != '_' &&
			character != '-' {
			return false
		}
	}

	return true
}

func SupportedHarness(name string) bool {
	return slices.ContainsFunc(
		harness.Supported(),
		func(id registry.Harness) bool { return string(id) == name },
	)
}

func validateHarness(entry HarnessConfig) error {
	if !ValidHarnessName(entry.Name) {
		return errHarnessNameInvalid
	}

	if entry.Name == HarnessTab {
		return errHarnessNameReserved
	}

	if len(entry.Command) == 0 && !SupportedHarness(entry.Name) {
		return errHarnessCommandEmpty
	}

	if len(entry.Command) > 0 && strings.TrimSpace(entry.Command[0]) == "" {
		return errHarnessCommandEmpty
	}

	return nil
}

func validPopupScope(scope string) bool {
	switch scope {
	case "", PopupScopeWindow, PopupScopeSession, PopupScopeDirectory:
		return true
	default:
		return false
	}
}

func configPath(path string) bool {
	if containsControlCharacter(path) {
		return false
	}

	return filepath.IsAbs(path) || path == "~" || strings.HasPrefix(path, "~/")
}
