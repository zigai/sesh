//go:build (linux || darwin) && integration

package restore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"

	"github.com/zigai/sesh/internal/snapshot/model"
)

func newIntegrationManifest() model.Manifest {
	return model.Manifest{
		Format:           "sesh",
		Version:          model.Schema,
		StartedUnixNano:  1000,
		FinishedUnixNano: 1001,
		Source: model.Source{
			TmuxVersion:    "3.6",
			LibraryVersion: "0.3.0",
			Consistency:    "checkpoint",
			Options:        nil,
			Environment:    nil,
		},
		Evidence: []model.Evidence{
			{Domain: "S01", Status: "verified", Reason: ""},
			{Domain: "S02", Status: "verified", Reason: ""},
			{Domain: "S03", Status: "verified", Reason: ""},
			{Domain: "S04", Status: "verified", Reason: ""},
			{Domain: "S05", Status: "verified", Reason: ""},
			{Domain: "S06", Status: "verified", Reason: ""},
			{Domain: "S07", Status: "verified", Reason: ""},
			{Domain: "S08", Status: "verified", Reason: ""},
			{Domain: "S09", Status: "verified", Reason: ""},
			{Domain: "S10", Status: "verified", Reason: ""},
		},
		Sessions: []model.Session{
			{
				ID:          "s0",
				Name:        model.Bytes("alpha"),
				Directory:   model.Bytes("/tmp"),
				Group:       "",
				Options:     nil,
				Environment: nil,
			},
		},
		Groups: nil,
		Windows: []model.Window{
			{
				ID:     "w0",
				Name:   model.Bytes("win-main"),
				Width:  80,
				Height: 24,
				Layout: model.Layout{
					Width:    80,
					Height:   24,
					Left:     0,
					Top:      0,
					Pane:     "p0",
					Axis:     "",
					Children: nil,
				},
				Zoomed:  false,
				Options: nil,
			},
		},
		Links: []model.Link{
			{Session: "s0", Window: "w0", Index: 1, Active: true, Last: false, Flags: nil},
		},
		Panes: []model.Pane{
			{
				ID:        "p0",
				Window:    "w0",
				Index:     0,
				Title:     model.Bytes("shell"),
				Directory: model.Bytes("/tmp"),
				Width:     80,
				Height:    24,
				Left:      0,
				Top:       0,
				Active:    true,
				Dead:      false,
				Options:   nil,
				Terminal: model.Terminal{
					Artifact:  "",
					History:   0,
					Alternate: false,
					CursorX:   0,
					CursorY:   0,
					Mode:      nil,
				},
				Launch: model.Launch{
					Executable:  nil,
					Arguments:   nil,
					Directory:   nil,
					Environment: nil,
					Birth:       nil,
					Recovery:    "unverified",
				},
			},
		},
		Artifacts: nil,
	}
}

func TestExecutor_ExecuteCompleteSession(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	manifest := newIntegrationManifest()

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		oopsErr, _ := oops.AsOops(err)
		t.Fatalf("BuildPlan failed: %+v, context: %v", err, oopsErr.Context())
	}

	cfg := DefaultExecuteConfig()
	cfg.LaunchProcesses = false

	executor := NewExecutor(server, manifest, cfg)

	report, err := executor.Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	if len(report.SessionsCreated) != 1 {
		t.Fatalf("expected 1 session created, got %d", len(report.SessionsCreated))
	}

	sess, err := server.FindSession(ctx, "alpha")
	if err != nil {
		t.Fatalf("FindSession alpha failed: %v", err)
	}

	info, err := sess.Info(ctx)
	if err != nil {
		t.Fatalf("sess.Info failed: %v", err)
	}

	if info.Name != "alpha" {
		t.Fatalf("expected session name alpha, got %q", info.Name)
	}
}

func TestExecutor_PreflightSessionCollision(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	preExisting, err := server.NewSession(ctx, gotmux.NewSessionOptions{
		Name:  "alpha",
		Start: gotmux.StartPolicyExistingOnly,
	})
	if err != nil {
		t.Fatalf("pre-creating session failed: %v", err)
	}

	manifest := newIntegrationManifest()

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	executor := NewExecutor(server, manifest, DefaultExecuteConfig())

	_, err = executor.Execute(ctx, plan, newMemoryJournal())
	if err == nil {
		t.Fatal("expected session collision error, got nil")
	}

	if !errors.Is(err, ErrSessionCollision) {
		t.Fatalf("expected ErrSessionCollision, got %v", err)
	}

	found, err := server.FindSession(ctx, "alpha")
	if err != nil {
		t.Fatalf("pre-existing session should still exist: %v", err)
	}

	if found.ID() != preExisting.ID() {
		t.Fatalf("session ID changed: %s vs %s", found.ID(), preExisting.ID())
	}
}

func TestExecutor_PreflightGroupCollision(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	leader, err := server.NewSession(ctx, gotmux.NewSessionOptions{
		Name:  "grp-shared",
		Start: gotmux.StartPolicyExistingOnly,
	})
	if err != nil {
		t.Fatalf("pre-creating group leader failed: %v", err)
	}

	follower, err := server.NewSession(ctx, gotmux.NewSessionOptions{
		Name:  "live-follower",
		Group: "grp-shared",
		Start: gotmux.StartPolicyExistingOnly,
	})
	if err != nil {
		t.Fatalf("pre-creating group follower failed: %v", err)
	}

	if err := leader.Rename(ctx, "live-leader"); err != nil {
		t.Fatalf("renaming group leader failed: %v", err)
	}

	manifest := newIntegrationManifest()
	manifest.Groups = []model.Group{
		{
			ID:      "g0",
			Name:    model.Bytes("grp-shared"),
			Members: []string{"s0"},
		},
	}
	manifest.Sessions[0].Group = "g0"

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	executor := NewExecutor(server, manifest, DefaultExecuteConfig())

	_, err = executor.Execute(ctx, plan, newMemoryJournal())
	if err == nil {
		t.Fatal("expected group collision error, got nil")
	}

	if !errors.Is(err, ErrGroupCollision) {
		t.Fatalf("expected ErrGroupCollision, got %v", err)
	}

	foundLeader, err := server.FindSession(ctx, "live-leader")
	if err != nil {
		t.Fatalf("pre-existing leader session should still exist: %v", err)
	}

	if foundLeader.ID() != leader.ID() {
		t.Fatalf("leader session ID changed: %s vs %s", foundLeader.ID(), leader.ID())
	}

	foundFollower, err := server.FindSession(ctx, "live-follower")
	if err != nil {
		t.Fatalf("pre-existing follower session should still exist: %v", err)
	}

	if foundFollower.ID() != follower.ID() {
		t.Fatalf("follower session ID changed: %s vs %s", foundFollower.ID(), follower.ID())
	}
}

func TestExecutor_MissingWorkingDirPolicy(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	manifest := newIntegrationManifest()
	nonExistentDir := filepath.Join(t.TempDir(), "does-not-exist")
	manifest.Panes[0].Directory = model.Bytes(nonExistentDir)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	cfgFailClosed := DefaultExecuteConfig()
	cfgFailClosed.MissingWorkingDir = MissingWorkingDirFail
	cfgFailClosed.LaunchProcesses = false

	executor := NewExecutor(server, manifest, cfgFailClosed)

	_, err = executor.Execute(ctx, plan, newMemoryJournal())
	if err == nil {
		t.Fatal("expected ErrWorkingDirNotFound, got nil")
	}

	if !errors.Is(err, ErrWorkingDirNotFound) {
		t.Fatalf("expected ErrWorkingDirNotFound, got %v", err)
	}

	cfgAllow := DefaultExecuteConfig()
	cfgAllow.MissingWorkingDir = MissingWorkingDirLaunch
	cfgAllow.LaunchProcesses = false

	allowServer := tmuxtest.NewServer(t)
	executorAllow := NewExecutor(allowServer, manifest, cfgAllow)

	report, err := executorAllow.Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("expected success under the launch policy, got %v", err)
	}

	if len(report.SessionsCreated) != 1 {
		t.Fatalf("expected 1 session created, got %d", len(report.SessionsCreated))
	}
}

func TestExecutor_FailureRetainsCreatedSession(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	manifest := newIntegrationManifest()

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	plan.Steps = append(plan.Steps, &ApplyLayoutStep{
		stepBase: newStep("invalid-step", []string{plan.Steps[0].ID()}),
		WindowID: "nonexistent-window-id",
		Layout:   model.Layout{Width: 10, Height: 10, Pane: "p0"},
	})

	cfg := DefaultExecuteConfig()
	cfg.LaunchProcesses = false

	executor := NewExecutor(server, manifest, cfg)

	_, err = executor.Execute(ctx, plan, newMemoryJournal())
	if err == nil {
		t.Fatal("expected execution failure, got nil")
	}

	_, findErr := server.FindSession(ctx, "alpha")
	if findErr != nil {
		t.Fatalf("expected session alpha to be retained, got %v", findErr)
	}
}

func TestExecutorPreservesSessionDirectoryUnderBaseIndexOne(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	if err := server.GlobalSessionOptions().Set(ctx, "base-index", "1"); err != nil {
		t.Fatalf("set base-index failed: %v", err)
	}

	sessionDir := t.TempDir()
	paneDir := t.TempDir()

	manifest := newIntegrationManifest()
	manifest.Sessions[0].Directory = model.Bytes(sessionDir)
	manifest.Links[0].Index = 1
	manifest.Panes[0].Directory = model.Bytes(paneDir)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	report, err := NewExecutor(server, manifest, DefaultExecuteConfig()).
		Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	restored, err := server.FindSession(ctx, "alpha")
	if err != nil {
		t.Fatalf("FindSession failed: %v", err)
	}

	info, err := restored.Info(ctx)
	if err != nil {
		t.Fatalf("session Info failed: %v", err)
	}

	if info.Path != sessionDir {
		t.Fatalf("restored session_path = %q, want %q", info.Path, sessionDir)
	}

	if _, err := ImportScopedState(ctx, server, plan, report.Receipts, Ownership{}); err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	verification, err := Verify(ctx, server, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	if !verification.Verified {
		t.Fatalf("Verify mismatches = %+v, want verified", verification.Mismatches)
	}
}

func TestExecutorPreservesSessionDirectoryWhenInitialPaneDiverges(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sessionDir := t.TempDir()
	paneDir := t.TempDir()

	manifest := newIntegrationManifest()
	manifest.Sessions[0].Directory = model.Bytes(sessionDir)
	manifest.Links[0].Index = 0
	manifest.Panes[0].Directory = model.Bytes(paneDir)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	cfg := DefaultExecuteConfig()
	cfg.LaunchProcesses = false

	report, err := NewExecutor(server, manifest, cfg).Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	restored, err := server.FindSession(ctx, "alpha")
	if err != nil {
		t.Fatalf("FindSession failed: %v", err)
	}

	info, err := restored.Info(ctx)
	if err != nil {
		t.Fatalf("session Info failed: %v", err)
	}

	if info.Path != sessionDir {
		t.Fatalf("restored session_path = %q, want %q", info.Path, sessionDir)
	}

	panes, err := server.Panes(ctx)
	if err != nil {
		t.Fatalf("server.Panes failed: %v", err)
	}

	wantPaneDir, err := filepath.EvalSymlinks(paneDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q) failed: %v", paneDir, err)
	}

	foundPane := false

	for _, pane := range panes {
		sid, ok := pane.SessionID.Get()
		if !ok || sid != restored.ID() {
			continue
		}

		foundPane = true

		gotPaneDir, evalErr := filepath.EvalSymlinks(pane.CurrentPath)
		if evalErr != nil {
			gotPaneDir = pane.CurrentPath
		}

		if gotPaneDir != wantPaneDir {
			t.Fatalf("initial pane cwd = %q, want %q", gotPaneDir, wantPaneDir)
		}
	}

	if !foundPane {
		t.Fatal("restored session has no panes")
	}

	if _, err := ImportScopedState(ctx, server, plan, report.Receipts, Ownership{}); err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	verification, err := Verify(ctx, server, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	if !verification.Verified {
		t.Fatalf("Verify mismatches = %+v, want verified", verification.Mismatches)
	}
}

func TestExecutorPreservesFollowerSessionDirectory(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	leaderDir := t.TempDir()
	followerDir := t.TempDir()

	manifest := newIntegrationManifest()
	manifest.Sessions[0].Directory = model.Bytes(leaderDir)
	manifest.Sessions[0].Group = "g0"
	manifest.Sessions = append(manifest.Sessions, model.Session{
		ID:        "s1",
		Name:      model.Bytes("beta"),
		Directory: model.Bytes(followerDir),
		Group:     "g0",
	})
	manifest.Groups = []model.Group{
		{ID: "g0", Name: model.Bytes("shared"), Members: []string{"s0", "s1"}},
	}
	manifest.Links = append(manifest.Links, model.Link{
		Session: "s1",
		Window:  "w0",
		Index:   1,
		Active:  true,
	})

	plan, err := BuildPlan(manifest, []string{"s0", "s1"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	report, err := NewExecutor(server, manifest, DefaultExecuteConfig()).
		Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	for name, wantDir := range map[string]string{"alpha": leaderDir, "beta": followerDir} {
		sess, err := server.FindSession(ctx, name)
		if err != nil {
			t.Fatalf("FindSession(%q) failed: %v", name, err)
		}

		info, err := sess.Info(ctx)
		if err != nil {
			t.Fatalf("Info(%q) failed: %v", name, err)
		}

		if info.Path != wantDir {
			t.Fatalf("session %q session_path = %q, want %q", name, info.Path, wantDir)
		}
	}

	if _, err := ImportScopedState(ctx, server, plan, report.Receipts, Ownership{}); err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	verification, err := Verify(ctx, server, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	if !verification.Verified {
		t.Fatalf("Verify mismatches = %+v, want verified", verification.Mismatches)
	}
}

func TestExecutorMissingSessionDirectoryPolicy(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	paneDir := t.TempDir()
	missingDir := filepath.Join(t.TempDir(), "missing-session-dir")

	manifest := newIntegrationManifest()
	manifest.Sessions[0].Directory = model.Bytes(missingDir)
	manifest.Links[0].Index = 1
	manifest.Panes[0].Directory = model.Bytes(paneDir)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	cfgFail := DefaultExecuteConfig()
	cfgFail.MissingWorkingDir = MissingWorkingDirFail

	_, err = NewExecutor(server, manifest, cfgFail).Execute(ctx, plan, newMemoryJournal())
	if !errors.Is(err, ErrWorkingDirNotFound) {
		t.Fatalf("Execute(fail policy) err = %v, want ErrWorkingDirNotFound", err)
	}

	cfgFallback := DefaultExecuteConfig()
	cfgFallback.MissingWorkingDir = MissingWorkingDirLaunch

	allowServer := tmuxtest.NewServer(t)

	report, err := NewExecutor(allowServer, manifest, cfgFallback).
		Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute(fallback policy) failed: %v", err)
	}

	if !hasPartialRequirement(report.Missing, "directory") {
		t.Fatalf("expected partial directory requirement, got %+v", report.Missing)
	}

	if _, err := ImportScopedState(
		ctx,
		allowServer,
		plan,
		report.Receipts,
		Ownership{},
	); err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	verification, err := Verify(ctx, allowServer, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	if !verification.Verified {
		t.Fatalf("Verify mismatches = %+v, want verified under fallback", verification.Mismatches)
	}
}

func TestVerifyReportsSessionDirectoryMismatch(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	actualDir := t.TempDir()
	expectedDir := t.TempDir()

	manifest := newIntegrationManifest()
	manifest.Sessions[0].Directory = model.Bytes(actualDir)
	manifest.Panes[0].Directory = model.Bytes(actualDir)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	report, err := NewExecutor(server, manifest, DefaultExecuteConfig()).
		Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	plan.SourceGraph.Sessions[0].Directory = model.Bytes(expectedDir)

	verification, err := Verify(ctx, server, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	if verification.Verified {
		t.Fatal("expected Verify to fail when session_path mismatches an existing directory")
	}

	found := false

	for _, mismatch := range verification.Mismatches {
		if mismatch.Domain == MismatchSession &&
			mismatch.Entity == "s0" &&
			mismatch.Reason == "session_directory_mismatch" {
			found = true

			break
		}
	}

	if !found {
		t.Fatalf("expected session_directory_mismatch, got %+v", verification.Mismatches)
	}
}
