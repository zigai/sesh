package config_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/zigai/sesh/internal/config"
)

func TestInitCreatesCommentedDefaultConfig(t *testing.T) {
	tempDir := t.TempDir()
	targetPath := filepath.Join(tempDir, "sesh", "config.toml")

	path, err := config.Init(config.WithInitPath(targetPath))
	if err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	if path != targetPath {
		t.Fatalf("Init() returned %q, want %q", path, targetPath)
	}

	fi, err := os.Lstat(targetPath)
	if err != nil {
		t.Fatalf("stat targetPath: %v", err)
	}

	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("file permissions = %o, want 0600", fi.Mode().Perm())
	}

	content, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("read targetPath: %v", err)
	}

	expected, err := os.ReadFile("default.toml")
	if err != nil {
		t.Fatalf("read default.toml: %v", err)
	}

	if !bytes.Equal(content, expected) {
		t.Fatal("Init() content did not match default.toml")
	}

	if _, err := config.Init(
		config.WithInitPath(targetPath),
		config.WithInitForce(false),
	); !errors.Is(
		err,
		config.ErrConfigExists,
	) {
		t.Fatalf("second Init() error = %v, want ErrConfigExists", err)
	}
}

func TestInitOverwritesWithForce(t *testing.T) {
	tempDir := t.TempDir()
	targetPath := filepath.Join(tempDir, "config.toml")

	if _, err := config.Init(config.WithInitPath(targetPath)); err != nil {
		t.Fatalf("first Init() error = %v", err)
	}

	if err := os.WriteFile(targetPath, []byte("corrupt"), 0o600); err != nil {
		t.Fatalf("corrupting config: %v", err)
	}

	if _, err := config.Init(
		config.WithInitPath(targetPath),
		config.WithInitForce(true),
	); err != nil {
		t.Fatalf("Init(force=true) error = %v", err)
	}

	content, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("reading forced config: %v", err)
	}

	if bytes.Equal(content, []byte("corrupt")) {
		t.Fatal("forced Init() did not overwrite corrupt file")
	}
}

func TestInitRejectsSymlinkTarget(t *testing.T) {
	tempDir := t.TempDir()

	realFile := filepath.Join(tempDir, "real.toml")
	if err := os.WriteFile(realFile, []byte("real"), 0o600); err != nil {
		t.Fatal(err)
	}

	symlinkTarget := filepath.Join(tempDir, "symlink.toml")
	if err := os.Symlink(realFile, symlinkTarget); err != nil {
		t.Fatal(err)
	}

	for _, force := range []bool{false, true} {
		_, err := config.Init(config.WithInitPath(symlinkTarget), config.WithInitForce(force))
		if !errors.Is(err, config.ErrConfigSymlink) {
			t.Fatalf("Init(force=%v) error = %v, want ErrConfigSymlink", force, err)
		}
	}

	content, err := os.ReadFile(realFile)
	if err != nil || string(content) != "real" {
		t.Fatalf("real file was altered through symlink: %v", err)
	}
}

func TestInitRejectsSymlinkDir(t *testing.T) {
	tempDir := t.TempDir()

	realDir := filepath.Join(tempDir, "real_dir")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}

	symlinkDir := filepath.Join(tempDir, "symlink_dir")
	if err := os.Symlink(realDir, symlinkDir); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{
		filepath.Join(symlinkDir, "config.toml"),
		filepath.Join(symlinkDir, "nested", "config.toml"),
	} {
		_, err := config.Init(config.WithInitPath(target))
		if !errors.Is(err, config.ErrConfigSymlink) {
			t.Fatalf("Init(%q) error = %v, want ErrConfigSymlink", target, err)
		}
	}
}

func TestLoadWithoutConfigDoesNotTouchDisk(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tempDir)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg == nil {
		t.Fatal("Load() returned nil config")
	}

	defaultPath := filepath.Join(tempDir, "sesh", "config.toml")
	if _, err := os.Lstat(defaultPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load() created file on disk: %v", err)
	}
}

func TestConcurrentInitWinnerIsFullValidConfig(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "concurrent_init.toml")

	const goroutines = 64

	var wg sync.WaitGroup

	start := make(chan struct{})
	errs := make([]error, goroutines)
	paths := make([]string, goroutines)

	for i := range goroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			<-start

			p, err := config.Init(config.WithInitPath(configPath), config.WithInitForce(false))
			errs[idx] = err
			paths[idx] = p
		}(i)
	}

	close(start)
	wg.Wait()

	winnerCount := 0

	for _, err := range errs {
		if err == nil {
			winnerCount++
		} else if !errors.Is(err, config.ErrConfigExists) {
			t.Fatalf("unexpected error from concurrent Init: %v", err)
		}
	}

	if winnerCount != 1 {
		t.Fatalf("winnerCount = %d, want exactly 1", winnerCount)
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	expected, err := os.ReadFile("default.toml")
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(data, expected) {
		t.Fatal("winning config does not match the complete default config")
	}

	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 || entries[0].Name() != filepath.Base(configPath) {
		t.Fatalf("concurrent initialization left staging files behind: %v", entries)
	}

	cfg, err := config.Load(config.WithExplicitPath(configPath))
	if err != nil {
		t.Fatalf("Load(concurrent_init) failed: %v", err)
	}

	if cfg.Theme.Primary != "#24c8ff" {
		t.Errorf("Theme.Primary = %q, want #24c8ff", cfg.Theme.Primary)
	}
}

func TestDefaultTemplateMatchesConfigSchema(t *testing.T) {
	raw, err := os.ReadFile("default.toml")
	if err != nil {
		t.Fatal(err)
	}

	settingPattern := regexp.MustCompile(`^# ([a-z0-9_]+ = .*)`)

	var uncommented strings.Builder

	for line := range strings.SplitSeq(string(raw), "\n") {
		if match := settingPattern.FindStringSubmatch(line); match != nil {
			uncommented.WriteString(match[1])
		} else {
			uncommented.WriteString(line)
		}

		uncommented.WriteByte('\n')
	}

	tomlText := uncommented.String()
	if _, err := config.Load(
		config.WithExplicitPath("-"),
		config.WithInput(strings.NewReader(tomlText)),
	); err != nil {
		t.Fatalf("uncommented default.toml failed strict config.Load: %v", err)
	}

	var decoded map[string]any
	if err := toml.Unmarshal([]byte(tomlText), &decoded); err != nil {
		t.Fatalf("toml.Unmarshal uncommented default.toml: %v", err)
	}

	optionalExamples := map[string]bool{
		"actions":                      true,
		"agent_sessions.session_order": true,
		"display.fields":               true,
		"inbox.labels":                 true,
		"keys.bind":                    true,
		"keys.sessions":                true,
		"menu.items":                   true,
		"projects.overrides":           true,
		"remote.connections":           true,
		"tasks.harness":                true,
		"tasks.layouts":                true,
		"theme.agent_status":           true,
	}

	if !strings.Contains(string(raw), "[theme.agent_status]") {
		t.Fatal("default.toml does not document [theme.agent_status]")
	}

	var checkType func(typ reflect.Type, table map[string]any, prefix string)

	checkType = func(typ reflect.Type, table map[string]any, prefix string) {
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}

		for field := range typ.Fields() {
			if !field.IsExported() {
				continue
			}

			tag, _, _ := strings.Cut(field.Tag.Get("toml"), ",")
			if tag == "" || tag == "-" {
				continue
			}

			fullKey := tag
			if prefix != "" {
				fullKey = prefix + "." + tag
			}

			if optionalExamples[fullKey] {
				continue
			}

			value, present := table[tag]
			if !present {
				t.Errorf("schema setting %q missing from default.toml", fullKey)
				continue
			}

			ft := field.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}

			if ft.Kind() == reflect.Struct {
				nested, ok := value.(map[string]any)
				if !ok {
					t.Errorf("schema section %q decoded to %T, want table", fullKey, value)
					continue
				}

				checkType(ft, nested, fullKey)
			}
		}
	}

	checkType(reflect.TypeFor[config.Config](), decoded, "")
}
