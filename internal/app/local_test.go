//go:build linux || darwin

package app

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/snapshot/store"
)

func TestConcurrentActionsShareTheRepository(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "snapshots")

	repo, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	repository := NewRepository(path)

	t.Cleanup(func() { _ = repository.Close() })

	local := NewLocal(LocalOptions{
		Config:             nil,
		Server:             nil,
		Repository:         repository,
		LeaseRoot:          "",
		HistoryPath:        "",
		AgentSource:        nil,
		Streams:            gotmux.Streams{In: nil, Out: nil, Err: nil},
		Source:             "test",
		DeferSwitchHistory: false,
		TaskLedger:         "",
		WorkState:          "",
		WorktreeDir:        "",
	})

	var group sync.WaitGroup

	for range 2 {
		group.Go(func() {
			if _, err := local.ResolveSubject(
				t.Context(),
				action.SubjectSavedSession,
				"",
				[]string{"missing"},
			); err == nil {
				t.Error("ResolveSubject found a session in an empty repository")
			}
		})
	}

	group.Wait()
}

func TestResolveExpandsTildeAndRejectsRelativeConfiguredPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cfg := config.DefaultConfig()
	cfg.Paths.DataDir = "~/sesh-data"
	cfg.AgentStatus.StorePath = "~/.local/state/aht/state.json"

	ws, err := Resolve(cfg, Locations{})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}

	if want := filepath.Join(home, "sesh-data", "snapshots"); ws.Repository != want {
		t.Fatalf("Repository = %q, want %q", ws.Repository, want)
	}

	if want := filepath.Join(home, ".local", "state", "aht", "state.json"); ws.AgentStore != want {
		t.Fatalf("AgentStore = %q, want %q", ws.AgentStore, want)
	}

	cfg.AgentStatus.StorePath = "relative/state.json"
	if _, err := Resolve(cfg, Locations{}); !errors.Is(err, config.ErrPathInvalid) {
		t.Fatalf("Resolve() relative StorePath error = %v, want ErrPathInvalid", err)
	}
}
