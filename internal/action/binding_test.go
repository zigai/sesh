package action_test

import (
	"errors"
	"testing"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
)

func configWithBinds(binds ...config.KeyBindConfig) *config.Config {
	cfg := config.DefaultConfig()
	cfg.Keys.Bind = binds

	return cfg
}

func bind(in string, key string, id string, params map[string]any) config.KeyBindConfig {
	return config.KeyBindConfig{Key: key, Action: id, In: in, Table: "", Params: params}
}

func boundTo(
	t *testing.T,
	bindings []action.Binding,
	in action.Surface,
	key string,
) (action.Binding, bool) {
	t.Helper()

	for _, binding := range bindings {
		if binding.In == in && binding.Key == key {
			return binding, true
		}
	}

	return action.Binding{}, false
}

func TestConfiguredBindingReplacesTheDefaultOnItsKey(t *testing.T) {
	t.Parallel()

	bindings, err := action.Bindings(configWithBinds(
		bind("picker", "alt+c", "session.rename", nil),
		bind("tmux", "F24", "agent.latest", nil),
		bind("tmux", "S-M-F12", "agent.back", nil),
	))
	if err != nil {
		t.Fatal(err)
	}

	if binding, ok := boundTo(
		t,
		bindings,
		action.SurfacePicker,
		"alt+c",
	); !ok ||
		binding.Action != action.SessionRename.ID {
		t.Fatalf("alt+c = %#v, want the configured action", binding)
	}

	if binding, ok := boundTo(
		t,
		bindings,
		action.SurfaceTmux,
		"S-F12",
	); !ok ||
		binding.Action != action.AgentLatest.ID {
		t.Fatalf("S-F12 written as F24 = %#v, want the configured action", binding)
	}

	if binding, ok := boundTo(
		t,
		bindings,
		action.SurfaceTmux,
		"M-S-F12",
	); !ok ||
		binding.Action != action.AgentBack.ID {
		t.Fatalf("M-S-F12 written as S-M-F12 = %#v, want the configured action", binding)
	}

	if binding, ok := boundTo(
		t,
		bindings,
		action.SurfacePicker,
		"alt+r",
	); !ok ||
		binding.Action != action.SessionRename.ID {
		t.Fatalf("untouched default alt+r = %#v", binding)
	}
}

func TestBindingWithoutActionRemovesTheDefault(t *testing.T) {
	t.Parallel()

	bindings, err := action.Bindings(configWithBinds(bind("picker", "alt+shift+x", "", nil)))
	if err != nil {
		t.Fatal(err)
	}

	if binding, ok := boundTo(t, bindings, action.SurfacePicker, "alt+X"); ok {
		t.Fatalf("unbound key still runs %s", binding.Action)
	}
}

func TestBindingsRejectBindingsTheirSurfaceCannotRun(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		binds []config.KeyBindConfig
		want  error
	}{
		"unknown action": {
			[]config.KeyBindConfig{bind("picker", "ctrl+g", "session.explode", nil)},
			action.ErrUnknownConfiguredAction,
		},
		"unknown surface": {
			[]config.KeyBindConfig{bind("shell", "ctrl+g", "session.create", nil)},
			action.ErrInvalidBinding,
		},
		"missing key": {
			[]config.KeyBindConfig{bind("picker", " ", "session.create", nil)},
			action.ErrInvalidBinding,
		},
		"picker table": {
			[]config.KeyBindConfig{
				{Key: "ctrl+g", Action: "session.create", In: "picker", Table: "root", Params: nil},
			},
			action.ErrInvalidBinding,
		},
		"client action in picker": {
			[]config.KeyBindConfig{bind("picker", "ctrl+g", "agent.next", nil)},
			action.ErrBindingUnsupported,
		},
		"tmux cannot prompt": {
			[]config.KeyBindConfig{bind("tmux", "M-c", "session.create", nil)},
			action.ErrMissingParam,
		},
		"unknown param": {
			[]config.KeyBindConfig{bind("tmux", "M-n", "agent.next", map[string]any{"global": true})},
			action.ErrUnknownParam,
		},
		"invalid param value": {
			[]config.KeyBindConfig{bind("tmux", "M-n", "agent.next", map[string]any{"local": "sometimes"})},
			action.ErrInvalidParam,
		},
		"key bound twice": {
			[]config.KeyBindConfig{
				bind("tmux", "M-n", "agent.next", nil),
				bind("tmux", "M-n", "agent.back", nil),
			},
			action.ErrDuplicateBinding,
		},
		"tmux key spelled twice": {
			[]config.KeyBindConfig{
				bind("tmux", "M-C-x", "agent.next", nil),
				bind("tmux", "C-M-x", "agent.back", nil),
			},
			action.ErrDuplicateBinding,
		},
		"picker key spelled twice": {
			[]config.KeyBindConfig{
				bind("picker", "alt+ctrl+g", "session.create", nil),
				bind("picker", "ctrl+alt+g", "session.rename", nil),
			},
			action.ErrDuplicateBinding,
		},
		"configured picker key": {
			[]config.KeyBindConfig{bind("picker", "?", "session.create", nil)},
			action.ErrPickerKeyReserved,
		},
		"fixed picker key": {
			[]config.KeyBindConfig{bind("picker", "ctrl+n", "session.create", nil)},
			action.ErrPickerKeyReserved,
		},
		"key types into search": {
			[]config.KeyBindConfig{bind("picker", "x", "session.create", nil)},
			action.ErrPickerKeyReserved,
		},
		"space types into search": {
			[]config.KeyBindConfig{bind("picker", "space", "session.create", nil)},
			action.ErrPickerKeyReserved,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if _, err := action.Bindings(
				configWithBinds(test.binds...),
			); !errors.Is(
				err,
				test.want,
			) {
				t.Fatalf("Bindings() error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestPickerBindingRejectsConfiguredSessionKey(t *testing.T) {
	t.Parallel()

	cfg := configWithBinds(bind("picker", "alt+w", "session.create", nil))
	cfg.Keys.SessionPrefix = "alt"
	cfg.Keys.Sessions = map[string]string{"web": "w"}

	if _, err := action.Bindings(cfg); !errors.Is(err, action.ErrPickerKeyReserved) {
		t.Fatalf("Bindings() error = %v, want %v", err, action.ErrPickerKeyReserved)
	}
}

func TestPickerBindingRejectsSessionPrefix(t *testing.T) {
	t.Parallel()

	cfg := configWithBinds(bind("picker", "tab", "session.create", nil))
	cfg.Keys.SessionPrefix = "tab"

	if _, err := action.Bindings(cfg); !errors.Is(err, action.ErrPickerKeyReserved) {
		t.Fatalf("Bindings() error = %v, want %v", err, action.ErrPickerKeyReserved)
	}
}

func TestTmuxBindingCarriesItsParams(t *testing.T) {
	t.Parallel()

	bindings, err := action.Bindings(
		configWithBinds(
			bind(
				"tmux",
				"M-c",
				"session.create",
				map[string]any{"name": "scratch", "dir": "~/work"},
			),
		),
	)
	if err != nil {
		t.Fatal(err)
	}

	binding, ok := boundTo(t, bindings, action.SurfaceTmux, "M-c")
	if !ok || binding.Table != action.DefaultTmuxTable ||
		binding.Values.String("name") != "scratch" ||
		binding.Values.String("dir") != "~/work" {
		t.Fatalf("M-c = %#v, want session.create in the root table with its params", binding)
	}
}

func TestRejectedActionParametersCarryInvalidArgumentCode(t *testing.T) {
	t.Parallel()

	linked, err := action.AgentLink.Bind(
		action.Subject{},
		action.Values{"item": {"w1"}, "pr": {"abc"}},
	)
	if action.CodeOf(err) != action.CodeInvalidArgument {
		t.Fatalf(
			"AgentLink code = %q, want %q (err=%v)",
			action.CodeOf(err),
			action.CodeInvalidArgument,
			err,
		)
	}

	if linked.Item != "w1" {
		t.Fatalf("AgentLink Item = %q, want w1", linked.Item)
	}

	_, err = action.SnapshotRestore.Bind(
		action.Subject{},
		action.Values{"operation": {"deploy-2026-12-06"}},
	)
	if action.CodeOf(err) != action.CodeInvalidArgument ||
		!errors.Is(err, action.ErrInvalidOperationID) {
		t.Fatalf(
			"SnapshotRestore code = %q err=%v, want ErrInvalidOperationID with invalidArgument",
			action.CodeOf(err),
			err,
		)
	}
}

func TestProjectOnlyMenuKeyIsNotGlobal(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultConfig()
	cfg.Menu.Items = map[string]config.MenuItemConfig{
		"ship": {Key: "alt+p", Run: []string{"true"}},
	}
	cfg.Projects.Overrides = map[string]config.ProjectConfig{
		"shop": {MenuItems: map[string]config.MenuItemConfig{
			"ship":   {Key: "alt+q"},
			"deploy": {Key: "alt+d", Run: []string{"true"}},
		}},
	}

	bindings, err := action.Bindings(cfg)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := boundTo(t, bindings, action.SurfacePicker, "alt+p"); !ok {
		t.Fatal("global alt+p binding missing")
	}

	for _, key := range []string{"alt+q", "alt+d"} {
		if _, ok := boundTo(t, bindings, action.SurfacePicker, key); ok {
			t.Errorf("picker key %q leaked globally", key)
		}
	}

	tildeCfg := config.DefaultConfig()
	tildeCfg.Projects.Overrides = map[string]config.ProjectConfig{
		"~/work/shop": {MenuItems: map[string]config.MenuItemConfig{
			"deploy": {Key: "alt+d", Run: []string{"true"}},
		}},
	}

	tildeBindings, err := action.Bindings(tildeCfg)
	if err != nil {
		t.Fatalf("valid tilde project menu override failed: %v", err)
	}

	if _, ok := boundTo(t, tildeBindings, action.SurfacePicker, "alt+d"); ok {
		t.Fatal("tilde project key alt+d leaked globally")
	}

	tildeCollide := config.DefaultConfig()

	tildeCollide.Projects.Overrides = map[string]config.ProjectConfig{
		"~/work/shop": {MenuItems: map[string]config.MenuItemConfig{
			"deploy": {Key: "alt+c", Run: []string{"true"}},
		}},
	}
	if _, err := action.Bindings(tildeCollide); !errors.Is(err, action.ErrDuplicateBinding) {
		t.Fatalf("tilde project override collision error = %v, want ErrDuplicateBinding", err)
	}
}

func TestPickerRejectsUnknownKeyNamesAndCollisions(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"banana", "ctrl+", "alt+banana"} {
		cfg := configWithBinds(bind("picker", key, "session.create", nil))
		if _, err := action.Bindings(cfg); err == nil {
			t.Errorf("picker bind %q accepted, want invalid key error", key)
		}
	}

	dupCfg := config.DefaultConfig()

	dupCfg.Menu.Items = map[string]config.MenuItemConfig{
		"alpha": {Key: "alt+p", Run: []string{"true"}},
		"bravo": {Key: "alt+p", Run: []string{"true"}},
	}
	if _, err := action.Bindings(dupCfg); !errors.Is(err, action.ErrDuplicateBinding) {
		t.Fatalf("duplicate menu item keys error = %v, want ErrDuplicateBinding", err)
	}

	collideCfg := config.DefaultConfig()

	collideCfg.Menu.Items = map[string]config.MenuItemConfig{
		"ship": {Key: "alt+c", Run: []string{"true"}},
	}
	if _, err := action.Bindings(collideCfg); !errors.Is(err, action.ErrDuplicateBinding) {
		t.Fatalf(
			"menu item key colliding with session.create error = %v, want ErrDuplicateBinding",
			err,
		)
	}

	if _, err := action.TaskNew.Bind(
		action.Subject{},
		action.Values{"harness": {"claude"}, "where": {"worktree"}},
	); action.CodeOf(err) != action.CodeInvalidArgument {
		t.Fatalf("TaskNew worktree without dir code = %q, err = %v", action.CodeOf(err), err)
	}

	if _, err := action.TaskNew.Bind(
		action.Subject{},
		action.Values{"harness": {"claude"}, "where": {"branch"}},
	); action.CodeOf(err) != action.CodeInvalidArgument {
		t.Fatalf("TaskNew branch without branch code = %q, err = %v", action.CodeOf(err), err)
	}
}
