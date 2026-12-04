package config_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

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
