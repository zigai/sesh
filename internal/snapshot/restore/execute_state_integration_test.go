//go:build (linux || darwin) && integration

package restore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	gotmux "github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/snapshot/capture"
	"github.com/zigai/sesh/internal/snapshot/model"
	"github.com/zigai/sesh/internal/snapshot/store"
)

type observedScopeState struct {
	SessionOptions map[string]string
	WindowOptions  map[string]string
	PaneOptions    map[string]string
	Environment    map[environmentKey]environmentShape
}

func readScopeState(t *testing.T, ctx context.Context, session gotmux.Session) observedScopeState {
	t.Helper()

	state := observedScopeState{
		SessionOptions: readLocalOptions(t, ctx, session.Options()),
		WindowOptions:  map[string]string{},
		PaneOptions:    map[string]string{},
		Environment:    map[environmentKey]environmentShape{},
	}

	environment, err := environmentTable(ctx, session.Environment())
	if err != nil {
		t.Fatalf("environmentTable failed: %v", err)
	}

	state.Environment = environment

	_, links, err := session.WindowInfos(ctx)
	if err != nil {
		t.Fatalf("WindowInfos failed: %v", err)
	}

	for _, link := range links {
		window := link.Handle().Window()

		maps.Copy(state.WindowOptions, readLocalOptions(t, ctx, window.Options()))

		panes, paneErr := window.Panes(ctx)
		if paneErr != nil {
			t.Fatalf("Panes failed: %v", paneErr)
		}

		for _, pane := range panes {
			maps.Copy(state.PaneOptions, readLocalOptions(t, ctx, pane.Handle().Options()))
		}
	}

	return state
}

func readLocalOptions(t *testing.T, ctx context.Context, scope optionScope) map[string]string {
	t.Helper()

	entries, err := scope.List(ctx)
	if err != nil {
		t.Fatalf("option listing failed: %v", err)
	}

	values := make(map[string]string, len(entries))

	for _, entry := range entries {
		if value, present := entry.Value.Get(); present {
			values[entry.Name] = value
		}
	}

	return values
}

func TestExecutorImportsScopedStateFaithfully(t *testing.T) {
	sourceServer := tmuxtest.NewServer(t)
	targetServer := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	source, sourceState := setupScopedStateSourceSession(t, ctx, sourceServer)

	observation, err := capture.Observe(ctx, sourceServer, []gotmux.SessionID{source.ID()})
	if err != nil {
		t.Fatalf("capture.Observe failed: %v", err)
	}

	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitObservationToRepo(t, ctx, repoDir, observation)

	plan, err := BuildPlan(
		observation.Manifest,
		[]string{sessionIDByName(t, observation.Manifest, "state-source")},
	)
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}

	defer func() { _ = repo.Close() }()

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		"scoped-state",
		generation,
		targetServer.Endpoint().SocketPath,
		plan,
	)

	report, err := NewExecutor(targetServer, observation.Manifest, DefaultExecuteConfig()).
		Execute(ctx, plan, newPlanJournal(t, ctx, repo, operation))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	importReport, err := ImportScopedState(ctx, targetServer, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	if importReport.Sessions != 1 || importReport.Options == 0 || importReport.Environment == 0 {
		t.Fatalf("expected scoped state to be applied, got %+v", importReport)
	}

	target, err := targetServer.FindSession(ctx, "state-source")
	if err != nil {
		t.Fatalf("FindSession failed: %v", err)
	}

	targetState := readScopeState(t, ctx, target)

	assertTargetScopedOptionsAndEnv(t, sourceState, targetState)

	verification, err := Verify(ctx, targetServer, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	if !verification.Verified {
		t.Fatalf("independent verification failed: %+v", verification.Mismatches)
	}
}

func TestExecutorNeverMutatesGlobalScopes(t *testing.T) {
	sourceServer := tmuxtest.NewServer(t)
	targetServer := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	if err := sourceServer.GlobalSessionOptions().SetStatus(ctx, "off"); err != nil {
		t.Fatalf("setting source global option failed: %v", err)
	}

	source, err := sourceServer.NewSession(
		ctx,
		gotmux.NewSessionOptions{
			Name:    "global-source",
			Program: gotmux.Exec("sleep", "300"),
			Start:   gotmux.StartPolicyExistingOnly,
		},
	)
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}

	disableAutomaticRename(t, ctx, source)

	observation, err := capture.Observe(ctx, sourceServer, []gotmux.SessionID{source.ID()})
	if err != nil {
		t.Fatalf("capture.Observe failed: %v", err)
	}

	targetBefore, err := targetServer.GlobalSessionOptions().Get(ctx, "status")
	if err != nil {
		t.Fatalf("reading target global option failed: %v", err)
	}

	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitObservationToRepo(t, ctx, repoDir, observation)

	plan, err := BuildPlan(
		observation.Manifest,
		[]string{sessionIDByName(t, observation.Manifest, "global-source")},
	)
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}

	defer func() { _ = repo.Close() }()

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		"global-scope",
		generation,
		targetServer.Endpoint().SocketPath,
		plan,
	)

	report, err := NewExecutor(targetServer, observation.Manifest, DefaultExecuteConfig()).
		Execute(ctx, plan, newPlanJournal(t, ctx, repo, operation))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	importReport, err := ImportScopedState(ctx, targetServer, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	if !hasPartialRequirement(importReport.Missing, "options") {
		t.Fatalf("expected a partial global option classification, got %+v", importReport.Missing)
	}

	targetAfter, err := targetServer.GlobalSessionOptions().Get(ctx, "status")
	if err != nil {
		t.Fatalf("reading target global option failed: %v", err)
	}

	if targetBefore.Local != targetAfter.Local {
		t.Fatalf(
			"global scope must not be mutated: before %+v after %+v",
			targetBefore,
			targetAfter,
		)
	}
}

func TestExecutorRestoresEmptySessionHookArray(t *testing.T) {
	sourceServer := tmuxtest.NewServer(t)
	targetServer := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	if err := sourceServer.GlobalSessionOptions().
		Set(ctx, "client-attached[1]", "run-shell true"); err != nil {
		t.Fatalf("setting global hook failed: %v", err)
	}

	source, err := sourceServer.NewSession(
		ctx,
		gotmux.NewSessionOptions{
			Name:    "hook-source",
			Program: gotmux.Exec("sleep", "300"),
			Start:   gotmux.StartPolicyExistingOnly,
		},
	)
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}

	disableAutomaticRename(t, ctx, source)

	if err := source.Options().Set(ctx, "client-attached", ""); err != nil {
		t.Fatalf("emptying session hook failed: %v", err)
	}

	plan, receipts := restoreSessionWithScopedState(
		t,
		ctx,
		sourceServer,
		targetServer,
		source,
		"hook-source",
	)

	target, err := targetServer.FindSession(ctx, "hook-source")
	if err != nil {
		t.Fatalf("FindSession failed: %v", err)
	}

	entries, err := target.Options().
		ListWith(ctx, gotmux.ListOptionOptions{Inherited: false, Hooks: true})
	if err != nil {
		t.Fatalf("listing target hooks failed: %v", err)
	}

	hooks := slices.DeleteFunc(slices.Clone(entries), func(entry gotmux.OptionEntry) bool {
		return !strings.HasPrefix(entry.Name, "client-attached")
	})
	if len(hooks) != 1 || hooks[0].Name != "client-attached" ||
		hooks[0].Value.State() == gotmux.ValueStatePresent {
		t.Fatalf("target session hooks = %+v, want only the empty client-attached array", hooks)
	}

	assertRestoreVerified(t, ctx, targetServer, plan, receipts)
}

func TestRestoreOfWindowWithFloatingPaneVerifies(t *testing.T) {
	sourceServer := tmuxtest.NewServer(t)
	targetServer := tmuxtest.NewServer(t)

	requireFloatingPanes(t, sourceServer)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	source, err := sourceServer.NewSession(
		ctx,
		gotmux.NewSessionOptions{
			Name:    "floating-source",
			Program: gotmux.Exec("sleep", "300"),
			Start:   gotmux.StartPolicyExistingOnly,
			Size:    gotmux.Size{Width: 100, Height: 35},
		},
	)
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}

	disableAutomaticRename(t, ctx, source)

	windows, _, err := source.WindowInfos(ctx)
	if err != nil {
		t.Fatalf("WindowInfos failed: %v", err)
	}

	first, err := windows[0].Handle().ActivePane(ctx)
	if err != nil {
		t.Fatalf("ActivePane failed: %v", err)
	}

	if _, err := first.Split(
		ctx,
		gotmux.SplitOptions{Program: gotmux.Exec("sleep", "300")},
	); err != nil {
		t.Fatalf("Split failed: %v", err)
	}

	if _, err := first.NewPane(
		ctx,
		gotmux.NewPaneOptions{
			Width:   "20",
			Height:  "5",
			X:       "3",
			Y:       "3",
			Program: gotmux.Exec("sleep", "300"),
			Select:  true,
		},
	); err != nil {
		t.Fatalf("NewPane failed: %v", err)
	}

	plan, receipts := restoreSessionWithScopedState(
		t,
		ctx,
		sourceServer,
		targetServer,
		source,
		"floating-source",
	)

	assertRestoreVerified(t, ctx, targetServer, plan, receipts)

	target, err := targetServer.FindSession(ctx, "floating-source")
	if err != nil {
		t.Fatalf("FindSession failed: %v", err)
	}

	targetWindows, _, err := target.WindowInfos(ctx)
	if err != nil {
		t.Fatalf("WindowInfos failed: %v", err)
	}

	panes, err := targetWindows[0].Handle().Panes(ctx)
	if err != nil {
		t.Fatalf("Panes failed: %v", err)
	}

	if len(panes) != 2 {
		t.Fatalf("restored window has %d panes, want the 2 tiled panes", len(panes))
	}
}

func restoreSessionWithScopedState(
	t *testing.T,
	ctx context.Context,
	sourceServer *gotmux.Server, targetServer *gotmux.Server,
	source gotmux.Session,
	name string,
) (Plan, map[string]string) {
	t.Helper()

	plan, receipts := executeSessionRestore(t, ctx, sourceServer, targetServer, source, name)

	if _, err := ImportScopedState(ctx, targetServer, plan, receipts, Ownership{}); err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	return plan, receipts
}

func executeSessionRestore(
	t *testing.T,
	ctx context.Context,
	sourceServer *gotmux.Server, targetServer *gotmux.Server,
	source gotmux.Session,
	name string,
) (Plan, map[string]string) {
	t.Helper()

	observation, err := capture.Observe(ctx, sourceServer, []gotmux.SessionID{source.ID()})
	if err != nil {
		t.Fatalf("capture.Observe failed: %v", err)
	}

	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitObservationToRepo(t, ctx, repoDir, observation)

	plan, err := BuildPlan(
		observation.Manifest,
		[]string{sessionIDByName(t, observation.Manifest, name)},
	)
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}

	t.Cleanup(func() { _ = repo.Close() })

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		name,
		generation,
		targetServer.Endpoint().SocketPath,
		plan,
	)

	report, err := NewExecutor(targetServer, observation.Manifest, DefaultExecuteConfig()).
		Execute(ctx, plan, newPlanJournal(t, ctx, repo, operation))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	return plan, report.Receipts
}

func TestScopedImportHandsTrackerStyledWindowBackWithSavedStyle(t *testing.T) {
	sourceServer := tmuxtest.NewServer(t)
	targetServer := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	source, err := sourceServer.NewSession(ctx, gotmux.NewSessionOptions{
		Name:    "styled-source",
		Program: gotmux.Exec("sleep", "300"),
		Start:   gotmux.StartPolicyExistingOnly,
	})
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}

	disableAutomaticRename(t, ctx, source)

	sourceWindows, _, err := source.WindowInfos(ctx)
	if err != nil || len(sourceWindows) != 1 {
		t.Fatalf("source windows = %v, err = %v", sourceWindows, err)
	}

	if err := sourceWindows[0].Handle().
		Options().
		Set(ctx, "window-status-style", "fg=red"); err != nil {
		t.Fatalf("setting saved window style failed: %v", err)
	}

	plan, receipts := executeSessionRestore(
		t,
		ctx,
		sourceServer,
		targetServer,
		source,
		"styled-source",
	)

	target, err := targetServer.FindSession(ctx, "styled-source")
	if err != nil {
		t.Fatalf("FindSession failed: %v", err)
	}

	targetWindows, _, err := target.WindowInfos(ctx)
	if err != nil || len(targetWindows) != 1 {
		t.Fatalf("target windows = %v, err = %v", targetWindows, err)
	}

	window := targetWindows[0].Handle()
	windowID := string(window.ID())
	tracker := agents.NewTmuxStyleController(targetServer, true, false)

	// The agent tracker runs during restore and styles a window as soon as its agent pane exists.
	if err := tracker.SetWindowStyle(ctx, windowID, "fg=blue"); err != nil {
		t.Fatalf("styling restored window failed: %v", err)
	}

	marker, trackerOptions := agents.StyledWindowOptions()
	ownership := Ownership{TrackerMarker: marker, TrackerOptions: trackerOptions}

	if _, err := ImportScopedState(ctx, targetServer, plan, receipts, ownership); err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	if err := tracker.SetWindowStyle(ctx, windowID, "fg=green"); err != nil {
		t.Fatalf("restyling restored window failed: %v", err)
	}

	if got := readLocalOptions(t, ctx, window.Options())["window-status-style"]; got != "fg=green" {
		t.Fatalf("window style after agent update = %q, want the tracker's fg=green", got)
	}

	if err := tracker.ClearWindowStyle(ctx, windowID); err != nil {
		t.Fatalf("releasing restored window failed: %v", err)
	}

	if got := readLocalOptions(t, ctx, window.Options())["window-status-style"]; got != "fg=red" {
		t.Fatalf("window style after release = %q, want the saved fg=red", got)
	}
}

func assertRestoreVerified(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	plan Plan,
	receipts map[string]string,
) {
	t.Helper()

	verification, err := Verify(ctx, server, plan, receipts, Ownership{})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	if !verification.Verified {
		t.Fatalf("verification failed: %+v", verification.Mismatches)
	}
}

func TestInheritedOptionsFollowTargetGlobalConfiguration(t *testing.T) {
	sourceServer := tmuxtest.NewServer(t)
	targetServer := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	observation := observeInheritedSource(t, ctx, sourceServer)
	unrelated := setupInheritedTarget(t, ctx, targetServer)
	plan, receipts := executeInheritedRestore(t, ctx, targetServer, observation)
	restored := findSession(t, ctx, targetServer, "inherited-source")

	assertInheritedRestoreState(t, ctx, targetServer, restored, unrelated)
	assertChildEnvironment(t, ctx, restored, inheritedChildEnvironment)

	if err := targetServer.GlobalSessionOptions().
		Set(ctx, "status-left", "target-drift"); err != nil {
		t.Fatalf("drifting target global option failed: %v", err)
	}

	if err := targetServer.Environment().Set(ctx, "SESH_GLOBAL", "target-drift"); err != nil {
		t.Fatalf("drifting target global environment failed: %v", err)
	}

	assertOptionValue(t, ctx, restored.Options(), "status-left", "target-drift", false)
	assertChildEnvironment(t, ctx, restored, inheritedChildEnvironment)

	mismatches, err := ObserveScopedStateConflicts(ctx, targetServer, plan, receipts, Ownership{})
	if err != nil {
		t.Fatalf("ObserveScopedStateConflicts failed: %v", err)
	}

	if len(mismatches) != 0 {
		t.Fatalf("inherited option drift reported unexpected conflicts: %+v", mismatches)
	}
}

func windowPaneIndexes(t *testing.T, ctx context.Context, window gotmux.Window) []int {
	t.Helper()

	panes, err := window.Panes(ctx)
	if err != nil {
		t.Fatalf("Panes failed: %v", err)
	}

	indexes := make([]int, len(panes))
	for index, pane := range panes {
		indexes[index] = pane.Index
	}

	slices.Sort(indexes)

	return indexes
}

func requirePaneIndexes(t *testing.T, got []int, want []int) {
	t.Helper()

	if !slices.Equal(got, want) {
		t.Fatalf("pane indexes = %v, want %v", got, want)
	}
}

func createTwoPaneSession(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	name string,
) (gotmux.Session, gotmux.Window) {
	t.Helper()

	session, err := server.NewSession(ctx, gotmux.NewSessionOptions{
		Name: name, Program: gotmux.Exec("sleep", "300"), Start: gotmux.StartPolicyExistingOnly,
	})
	if err != nil {
		t.Fatalf("creating %s failed: %v", name, err)
	}

	disableAutomaticRename(t, ctx, session)

	_, links, err := session.WindowInfos(ctx)
	if err != nil || len(links) != 1 {
		t.Fatalf("%s WindowInfos failed: %v, links=%d", name, err, len(links))
	}

	window := links[0].Handle().Window()

	pane, err := window.ActivePane(ctx)
	if err != nil {
		t.Fatalf("%s ActivePane failed: %v", name, err)
	}

	if _, err := pane.Split(
		ctx,
		gotmux.SplitOptions{Program: gotmux.Exec("sleep", "300")},
	); err != nil {
		t.Fatalf("%s Split failed: %v", name, err)
	}

	return session, window
}

func restorePaneIndexPlan(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	observation capture.Observation,
	plan Plan,
) (ExecutionReport, gotmux.Window) {
	t.Helper()

	report, err := NewExecutor(
		server,
		observation.Manifest,
		DefaultExecuteConfig(),
	).Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	if _, err := ImportScopedState(ctx, server, plan, report.Receipts, Ownership{}); err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	identities, err := ResolveRuntimeIdentities(ctx, server, plan, report.Receipts)
	if err != nil {
		t.Fatalf("ResolveRuntimeIdentities failed: %v", err)
	}

	window, err := server.Window(ctx, identities.Windows[observation.Manifest.Windows[0].ID])
	if err != nil {
		t.Fatalf("resolving restored window failed: %v", err)
	}

	return report, window
}

func assertPaneIndexVerification(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	plan Plan,
	receipts map[string]string,
) {
	t.Helper()

	verified, err := Verify(ctx, server, plan, receipts, Ownership{})
	if err != nil || !verified.Verified {
		t.Fatalf("exact pane indexes did not verify: %+v, %v", verified, err)
	}

	wrongPlan := plan
	wrongPlan.SourceGraph.Panes = slices.Clone(plan.SourceGraph.Panes)
	wrongPlan.SourceGraph.Panes[0].Index += 10

	mismatch, err := Verify(ctx, server, wrongPlan, receipts, Ownership{})
	if err != nil {
		t.Fatalf("Verify wrong pane index failed: %v", err)
	}

	if !slices.ContainsFunc(mismatch.Mismatches, func(entry VerificationMismatch) bool {
		return entry.Domain == MismatchPane && entry.Reason == "pane_index_mismatch"
	}) {
		t.Fatalf("wrong pane index was not reported: %+v", mismatch.Mismatches)
	}
}

func TestPaneIndexesRestoreAcrossTargetDefaults(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	sourceServer := tmuxtest.NewServer(t)

	source, sourceWindow := createTwoPaneSession(t, ctx, sourceServer, "pane-index-source")
	if err := sourceWindow.Options().Set(ctx, "pane-base-index", "7"); err != nil {
		t.Fatalf("setting source window pane base index failed: %v", err)
	}

	requirePaneIndexes(t, windowPaneIndexes(t, ctx, sourceWindow), []int{7, 8})

	observation, err := capture.Observe(ctx, sourceServer, []gotmux.SessionID{source.ID()})
	if err != nil {
		t.Fatalf("capture.Observe failed: %v", err)
	}

	plan, err := BuildPlan(
		observation.Manifest,
		[]string{sessionIDByName(t, observation.Manifest, "pane-index-source")},
	)
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	targetServer := tmuxtest.NewServer(t)
	if err := targetServer.GlobalWindowOptions().Set(ctx, "pane-base-index", "2"); err != nil {
		t.Fatalf("setting target pane base index failed: %v", err)
	}

	_, unrelatedWindow := createTwoPaneSession(t, ctx, targetServer, "pane-index-unrelated")
	requirePaneIndexes(t, windowPaneIndexes(t, ctx, unrelatedWindow), []int{2, 3})

	report, restoredWindow := restorePaneIndexPlan(t, ctx, targetServer, observation, plan)
	requirePaneIndexes(t, windowPaneIndexes(t, ctx, restoredWindow), []int{7, 8})
	requirePaneIndexes(t, windowPaneIndexes(t, ctx, unrelatedWindow), []int{2, 3})
	assertOptionValue(t, ctx, targetServer.GlobalWindowOptions(), "pane-base-index", "2", true)

	assertPaneIndexVerification(t, ctx, targetServer, plan, report.Receipts)
}

func TestPaneIndexesVerifyUnderInheritedTargetBaseIndex(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	sourceServer := tmuxtest.NewServer(t)
	if err := sourceServer.GlobalWindowOptions().Set(ctx, "pane-base-index", "7"); err != nil {
		t.Fatalf("setting source global pane base index failed: %v", err)
	}

	source, sourceWindow := createTwoPaneSession(t, ctx, sourceServer, "pane-index-inherited")
	requirePaneIndexes(t, windowPaneIndexes(t, ctx, sourceWindow), []int{7, 8})

	observation, err := capture.Observe(ctx, sourceServer, []gotmux.SessionID{source.ID()})
	if err != nil {
		t.Fatalf("capture.Observe failed: %v", err)
	}

	plan, err := BuildPlan(
		observation.Manifest,
		[]string{sessionIDByName(t, observation.Manifest, "pane-index-inherited")},
	)
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	targetServer := tmuxtest.NewServer(t)
	if err := targetServer.GlobalWindowOptions().Set(ctx, "pane-base-index", "2"); err != nil {
		t.Fatalf("setting target global pane base index failed: %v", err)
	}

	report, restoredWindow := restorePaneIndexPlan(t, ctx, targetServer, observation, plan)
	requirePaneIndexes(t, windowPaneIndexes(t, ctx, restoredWindow), []int{2, 3})
	assertPaneIndexVerification(t, ctx, targetServer, plan, report.Receipts)
}

func TestVerifyReportsPaneTitleRewrittenByRunningProgramAsAdvisory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	sourceServer := tmuxtest.NewServer(t)
	source, _ := createTwoPaneSession(t, ctx, sourceServer, "title-advisory-source")

	observation, err := capture.Observe(ctx, sourceServer, []gotmux.SessionID{source.ID()})
	if err != nil {
		t.Fatalf("capture.Observe failed: %v", err)
	}

	plan, err := BuildPlan(
		observation.Manifest,
		[]string{sessionIDByName(t, observation.Manifest, "title-advisory-source")},
	)
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	targetServer := tmuxtest.NewServer(t)
	report, restoredWindow := restorePaneIndexPlan(t, ctx, targetServer, observation, plan)

	pane, err := restoredWindow.ActivePane(ctx)
	if err != nil {
		t.Fatalf("ActivePane failed: %v", err)
	}

	if err := pane.SetTitle(ctx, "title rewritten by a program after launch"); err != nil {
		t.Fatalf("SetTitle failed: %v", err)
	}

	verification, err := Verify(ctx, targetServer, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	if !verification.Verified || len(verification.Mismatches) != 0 {
		t.Fatalf("a rewritten title must not fail verification: %+v", verification)
	}

	if !slices.ContainsFunc(verification.Advisories, func(entry VerificationMismatch) bool {
		return entry.Domain == MismatchPane && entry.Reason == "pane_title_changed"
	}) {
		t.Fatalf("rewritten title was not reported as an advisory: %+v", verification.Advisories)
	}
}

var agentTrackerOwnership = Ownership{
	TrackerMarker:  "@sesh-agent-style",
	TrackerOptions: []string{"window-status-style", "window-status-bell-style"},
}

type restoredVerifyFixture struct {
	server   *gotmux.Server
	plan     Plan
	receipts map[string]string
	session  gotmux.Session
	windows  []gotmux.Window
}

func restoreTwoWindowSession(t *testing.T, ctx context.Context, name string) restoredVerifyFixture {
	t.Helper()

	sourceServer := tmuxtest.NewServer(t)

	source, _ := createTwoPaneSession(t, ctx, sourceServer, name)
	if _, err := source.NewWindow(ctx, gotmux.NewWindowOptions{
		Program: gotmux.Exec("sleep", "300"),
	}); err != nil {
		t.Fatalf("NewWindow failed: %v", err)
	}

	disableAutomaticRename(t, ctx, source)

	observation, err := capture.Observe(ctx, sourceServer, []gotmux.SessionID{source.ID()})
	if err != nil {
		t.Fatalf("capture.Observe failed: %v", err)
	}

	plan, err := BuildPlan(
		observation.Manifest,
		[]string{sessionIDByName(t, observation.Manifest, name)},
	)
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	targetServer := tmuxtest.NewServer(t)
	if err := targetServer.GlobalSessionOptions().
		SetWith(ctx, "update-environment", gotmux.SetOptionOptions{
			Value:  gotmux.PresentValue("CLIENT_LOGIN_VARIABLE"),
			Append: true,
		}); err != nil {
		t.Fatalf("adding a client environment variable failed: %v", err)
	}

	report, _ := restorePaneIndexPlan(t, ctx, targetServer, observation, plan)

	identities, err := ResolveRuntimeIdentities(ctx, targetServer, plan, report.Receipts)
	if err != nil {
		t.Fatalf("ResolveRuntimeIdentities failed: %v", err)
	}

	session, err := targetServer.Session(ctx, identities.Sessions[plan.SourceGraph.Sessions[0].ID])
	if err != nil {
		t.Fatalf("resolving restored session failed: %v", err)
	}

	windows := make([]gotmux.Window, 0, len(plan.SourceGraph.Windows))
	for _, window := range plan.SourceGraph.Windows {
		handle, err := targetServer.Window(ctx, identities.Windows[window.ID])
		if err != nil {
			t.Fatalf("resolving restored window failed: %v", err)
		}

		windows = append(windows, handle)
	}

	return restoredVerifyFixture{
		server:   targetServer,
		plan:     plan,
		receipts: report.Receipts,
		session:  session,
		windows:  windows,
	}
}

func visitWithClient(t *testing.T, ctx context.Context, fixture restoredVerifyFixture) {
	t.Helper()

	connection, err := fixture.server.OpenControl(
		ctx,
		fixture.session.ID(),
		gotmux.ControlOptions{},
	)
	if err != nil {
		t.Fatalf("OpenControl failed: %v", err)
	}

	t.Cleanup(func() { _ = connection.Close() })
}

func requireVerification(
	t *testing.T,
	ctx context.Context,
	fixture restoredVerifyFixture,
	ownership Ownership,
) VerificationReport {
	t.Helper()

	verification, err := Verify(ctx, fixture.server, fixture.plan, fixture.receipts, ownership)
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	return verification
}

func findEntry(
	entries []VerificationMismatch,
	domain string,
	reason string,
) (VerificationMismatch, bool) {
	index := slices.IndexFunc(entries, func(entry VerificationMismatch) bool {
		return entry.Domain == domain && entry.Reason == reason
	})
	if index < 0 {
		return VerificationMismatch{}, false
	}

	return entries[index], true
}

func TestVerifyLeavesAgentTrackerWindowStylesToTheTracker(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	fixture := restoreTwoWindowSession(t, ctx, "tracker-style")
	options := fixture.windows[0].Options()

	if err := options.SetUser(ctx, "@sesh-agent-style", "fg=black,bg=yellow"); err != nil {
		t.Fatalf("setting the tracker marker failed: %v", err)
	}

	if err := options.Set(ctx, "window-status-style", "fg=black,bg=yellow"); err != nil {
		t.Fatalf("setting the tracker style failed: %v", err)
	}

	verification := requireVerification(t, ctx, fixture, agentTrackerOwnership)
	if !verification.Verified || len(verification.Mismatches) != 0 {
		t.Fatalf("a tracker-styled window must not fail verification: %+v", verification)
	}

	advisory, ok := findEntry(
		verification.Advisories,
		MismatchOption,
		"option_set_by_agent_tracker",
	)
	if !ok || !slices.Equal(advisory.Names, []string{"@sesh-agent-style", "window-status-style"}) {
		t.Fatalf(
			"tracker style advisory = %+v, want both tracker options named",
			verification.Advisories,
		)
	}
}

func TestVerifyNamesWindowOptionsChangedWithoutTheTrackerMarker(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	fixture := restoreTwoWindowSession(t, ctx, "unmarked-style")

	if err := fixture.windows[0].Options().Set(ctx, "window-status-style", "fg=red"); err != nil {
		t.Fatalf("setting the window style failed: %v", err)
	}

	verification := requireVerification(t, ctx, fixture, agentTrackerOwnership)

	mismatch, ok := findEntry(verification.Mismatches, MismatchOption, "local_option_mismatch")
	if verification.Verified || !ok ||
		!slices.Equal(mismatch.Names, []string{"window-status-style"}) {
		t.Fatalf(
			"unmarked style change = %+v, want a mismatch naming window-status-style",
			verification,
		)
	}
}

func TestVerifyLeavesNavigationToAClientThatVisitedTheSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	fixture := restoreTwoWindowSession(t, ctx, "client-navigation")

	_, links, err := fixture.session.WindowInfos(ctx)
	if err != nil {
		t.Fatalf("WindowInfos failed: %v", err)
	}

	inactive := slices.IndexFunc(
		links,
		func(link gotmux.WindowLinkInfo) bool { return !link.Active },
	)
	if inactive < 0 {
		t.Fatalf("restored links = %+v, want an inactive window", links)
	}

	if err := links[inactive].Handle().Select(ctx); err != nil {
		t.Fatalf("selecting the inactive window failed: %v", err)
	}

	unvisited := requireVerification(t, ctx, fixture, Ownership{})
	if _, ok := findEntry(unvisited.Mismatches, MismatchNavigation, "active_slot_mismatch"); !ok {
		t.Fatalf("navigation changed without a client = %+v, want a mismatch", unvisited.Mismatches)
	}

	visitWithClient(t, ctx, fixture)

	visited := requireVerification(t, ctx, fixture, Ownership{})
	if _, ok := findEntry(visited.Mismatches, MismatchNavigation, "active_slot_mismatch"); ok {
		t.Fatalf(
			"navigation changed after a client visit = %+v, want no mismatch",
			visited.Mismatches,
		)
	}

	if _, ok := findEntry(
		visited.Advisories,
		MismatchNavigation,
		"navigation_changed_by_client",
	); !ok {
		t.Fatalf(
			"navigation changed after a client visit = %+v, want an advisory",
			visited.Advisories,
		)
	}
}

func TestVerifyLeavesUpdateEnvironmentVariablesToVisitingClients(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	fixture := restoreTwoWindowSession(t, ctx, "client-environment")
	visitWithClient(t, ctx, fixture)

	environment := fixture.session.Environment()
	if err := environment.Set(ctx, "CLIENT_LOGIN_VARIABLE", "from-client"); err != nil {
		t.Fatalf("setting the client variable failed: %v", err)
	}

	clientOnly := requireVerification(t, ctx, fixture, Ownership{})
	if _, ok := findEntry(clientOnly.Mismatches, MismatchEnvironment, "environment_mismatch"); ok {
		t.Fatalf("a client-set variable = %+v, want no mismatch", clientOnly.Mismatches)
	}

	advisory, ok := findEntry(
		clientOnly.Advisories,
		MismatchEnvironment,
		"environment_set_by_client",
	)
	if !ok || !slices.Equal(advisory.Names, []string{"CLIENT_LOGIN_VARIABLE"}) {
		t.Fatalf(
			"client-set variable advisories = %+v, want CLIENT_LOGIN_VARIABLE",
			clientOnly.Advisories,
		)
	}

	if err := environment.Set(ctx, "UNRELATED_VARIABLE", "changed"); err != nil {
		t.Fatalf("setting an unrelated variable failed: %v", err)
	}

	unrelated := requireVerification(t, ctx, fixture, Ownership{})

	mismatch, ok := findEntry(unrelated.Mismatches, MismatchEnvironment, "environment_mismatch")
	if !ok || !slices.Equal(mismatch.Names, []string{"UNRELATED_VARIABLE"}) {
		t.Fatalf(
			"unrelated variable = %+v, want a mismatch naming UNRELATED_VARIABLE",
			unrelated.Mismatches,
		)
	}
}

//nolint:dupword // the two trailing unset lines are distinct hidden variables.
const inheritedChildEnvironment = "source-global\nsource-local\n\n\n\nunset\nunset\n"

func observeInheritedSource(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
) capture.Observation {
	t.Helper()
	setInheritedFixture(t, ctx, server, "source")

	source, err := server.NewSession(ctx, gotmux.NewSessionOptions{
		Name:    "inherited-source",
		Program: gotmux.Exec("sleep", "300"),
		Start:   gotmux.StartPolicyExistingOnly,
	})
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}

	disableAutomaticRename(t, ctx, source)

	if err := source.Environment().Set(ctx, "SESH_OVERRIDE", "source-local"); err != nil {
		t.Fatalf("setting source session environment failed: %v", err)
	}

	if err := source.Environment().Remove(ctx, "SESH_REMOVED"); err != nil {
		t.Fatalf("removing source session environment failed: %v", err)
	}

	observation, err := capture.Observe(ctx, server, []gotmux.SessionID{source.ID()})
	if err != nil {
		t.Fatalf("capture.Observe failed: %v", err)
	}

	return observation
}

func setupInheritedTarget(t *testing.T, ctx context.Context, server *gotmux.Server) gotmux.Session {
	t.Helper()
	setInheritedFixture(t, ctx, server, "target")

	if err := server.Environment().Set(ctx, "SESH_TARGET_ONLY", "target-only"); err != nil {
		t.Fatalf("setting target-only environment failed: %v", err)
	}

	if err := server.Environment().
		SetHidden(ctx, "SESH_TARGET_ONLY_HIDDEN", "target-hidden"); err != nil {
		t.Fatalf("setting hidden target-only environment failed: %v", err)
	}

	unrelated, err := server.NewSession(ctx, gotmux.NewSessionOptions{
		Name:    "unrelated-inherited",
		Program: gotmux.Exec("sleep", "300"),
		Start:   gotmux.StartPolicyExistingOnly,
	})
	if err != nil {
		t.Fatalf("creating unrelated session failed: %v", err)
	}

	return unrelated
}

func executeInheritedRestore(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	observation capture.Observation,
) (Plan, map[string]string) {
	t.Helper()

	plan, err := BuildPlan(
		observation.Manifest,
		[]string{sessionIDByName(t, observation.Manifest, "inherited-source")},
	)
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitObservationToRepo(t, ctx, repoDir, observation)

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}

	t.Cleanup(func() { _ = repo.Close() })

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		"inherited-defaults",
		generation,
		server.Endpoint().SocketPath,
		plan,
	)

	report, err := NewExecutor(server, observation.Manifest, DefaultExecuteConfig()).
		Execute(ctx, plan, newPlanJournal(t, ctx, repo, operation))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	importReport, err := ImportScopedState(ctx, server, plan, report.Receipts, Ownership{})
	if err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	if !hasPartialRequirement(importReport.Missing, "options") ||
		!hasPartialRequirement(importReport.Missing, "environment") {
		t.Fatalf(
			"materialized inheritance must remain explicitly partial: %+v",
			importReport.Missing,
		)
	}

	return plan, report.Receipts
}

func findSession(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	name string,
) gotmux.Session {
	t.Helper()

	session, err := server.FindSession(ctx, name)
	if err != nil {
		t.Fatalf("FindSession failed: %v", err)
	}

	return session
}

func assertInheritedRestoreState(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	restored gotmux.Session, unrelated gotmux.Session,
) {
	t.Helper()
	assertOptionValue(t, ctx, restored.Options(), "status-left", "target", false)
	assertOptionValue(t, ctx, restored.Options(), "status-right", "target-right", false)
	assertOptionValue(t, ctx, restored.Options(), "status-format[9]", "target-array", false)

	_, restoredLinks, err := restored.WindowInfos(ctx)
	if err != nil || len(restoredLinks) != 1 {
		t.Fatalf("WindowInfos failed: %v %v", restoredLinks, err)
	}

	assertOptionValue(
		t,
		ctx,
		restoredLinks[0].Handle().Window().Options(),
		"window-style",
		"fg=blue",
		false,
	)
	assertOptionValue(t, ctx, unrelated.Options(), "status-left", "target", false)

	targetGlobal, err := server.GlobalSessionOptions().Get(ctx, "status-left")

	targetGlobalValue, targetGlobalPresent := targetGlobal.Effective.Get()
	if err != nil || !targetGlobalPresent || targetGlobalValue != "target" {
		t.Fatalf("target global option changed: %+v %v", targetGlobal, err)
	}

	targetOnly, err := restored.Environment().Get(ctx, "SESH_TARGET_ONLY")
	if err != nil || !targetOnly.Unset {
		t.Fatalf("target-only global environment was not locally masked: %+v %v", targetOnly, err)
	}

	hidden, err := restored.Environment().
		GetWith(ctx, "SESH_HIDDEN", gotmux.GetEnvironmentOptions{Hidden: true})

	hiddenValue, hiddenPresent := hidden.Value.Get()
	if err != nil || !hiddenPresent || hiddenValue != "source-hidden" || hidden.Unset {
		t.Fatalf("hidden source environment mismatch: %+v %v", hidden, err)
	}
}

func TestEnvironmentReinspectionPreservesMultilineValues(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	t.Run("global", func(t *testing.T) {
		server := tmuxtest.NewServer(t)
		if err := server.Environment().Set(ctx, "SESH_MULTILINE", "first\nsecond"); err != nil {
			t.Fatalf("setting multiline global environment failed: %v", err)
		}

		table, err := environmentTable(ctx, server.Environment())
		if err != nil {
			t.Fatalf("reading multiline global environment failed: %v", err)
		}

		if got := table[environmentKey{name: "SESH_MULTILINE", hidden: false}]; got.value != "first\nsecond" ||
			got.unset {
			t.Fatalf("multiline global environment was truncated: %+v", got)
		}

		if _, fabricated := table[environmentKey{name: "second", hidden: false}]; fabricated {
			t.Fatal("multiline global environment fabricated a continuation entry")
		}
	})

	t.Run("session", func(t *testing.T) {
		server := tmuxtest.NewServer(t)

		session, err := server.NewSession(ctx, gotmux.NewSessionOptions{
			Name:    "multiline-session",
			Program: gotmux.Exec("sleep", "300"),
			Start:   gotmux.StartPolicyExistingOnly,
		})
		if err != nil {
			t.Fatalf("NewSession failed: %v", err)
		}

		if err := session.Environment().Set(ctx, "SESH_MULTILINE", "first\nsecond"); err != nil {
			t.Fatalf("setting multiline session environment failed: %v", err)
		}

		table, err := environmentTable(ctx, session.Environment())
		if err != nil {
			t.Fatalf("reading multiline session environment failed: %v", err)
		}

		if got := table[environmentKey{name: "SESH_MULTILINE", hidden: false}]; got.value != "first\nsecond" ||
			got.unset {
			t.Fatalf("multiline session environment was truncated: %+v", got)
		}

		if _, fabricated := table[environmentKey{name: "second", hidden: false}]; fabricated {
			t.Fatal("multiline session environment fabricated a continuation entry")
		}
	})
}

func setInheritedFixture(t *testing.T, ctx context.Context, server *gotmux.Server, value string) {
	t.Helper()

	fixture := inheritedFixtureValuesFor(value)
	setInheritedOptions(t, ctx, server, fixture)
	setInheritedEnvironment(t, ctx, server, fixture)
}

type inheritedFixtureValues struct {
	statusLeft  string
	statusRight string
	array       string
	windowStyle string
	global      string
	override    string
	removed     string
	empty       string
	hidden      string
}

func inheritedFixtureValuesFor(value string) inheritedFixtureValues {
	if value == "source" {
		return inheritedFixtureValues{
			statusLeft:  value,
			statusRight: "",
			array:       "source-array",
			windowStyle: "fg=red",
			global:      "source-global",
			override:    "source-global",
			removed:     value,
			empty:       "",
			hidden:      "source-hidden",
		}
	}

	return inheritedFixtureValues{
		statusLeft:  value,
		statusRight: "target-right",
		array:       "target-array",
		windowStyle: "fg=blue",
		global:      value + "-global",
		override:    value + "-global",
		removed:     value,
		empty:       "target-nonempty",
		hidden:      "target-hidden",
	}
}

func setInheritedOptions(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	fixture inheritedFixtureValues,
) {
	t.Helper()

	if err := server.GlobalSessionOptions().
		Set(ctx, "status-left", fixture.statusLeft); err != nil {
		t.Fatalf("setting global session option failed: %v", err)
	}

	if err := server.GlobalSessionOptions().
		Set(ctx, "status-right", fixture.statusRight); err != nil {
		t.Fatalf("setting empty-capable global option failed: %v", err)
	}

	if err := server.GlobalSessionOptions().
		Set(ctx, "status-format[9]", fixture.array); err != nil {
		t.Fatalf("setting global array option failed: %v", err)
	}

	if err := server.GlobalWindowOptions().
		Set(ctx, "window-style", fixture.windowStyle); err != nil {
		t.Fatalf("setting global window option failed: %v", err)
	}
}

func setInheritedEnvironment(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	fixture inheritedFixtureValues,
) {
	t.Helper()

	for name, content := range map[string]string{
		"SESH_GLOBAL": fixture.global, "SESH_OVERRIDE": fixture.override, "SESH_REMOVED": fixture.removed,
		"SESH_EMPTY": fixture.empty,
	} {
		if err := server.Environment().Set(ctx, name, content); err != nil {
			t.Fatalf("setting global environment failed: %v", err)
		}
	}

	if err := server.Environment().SetHidden(ctx, "SESH_HIDDEN", fixture.hidden); err != nil {
		t.Fatalf("setting hidden global environment failed: %v", err)
	}
}

func assertOptionValue(
	t *testing.T,
	ctx context.Context,
	scope optionScope,
	name string, want string,
	local bool,
) {
	t.Helper()

	entries, err := scope.ListWith(ctx, gotmux.ListOptionOptions{Inherited: true})
	if err != nil {
		t.Fatalf("listing options failed: %v", err)
	}

	for _, entry := range entries {
		value, present := entry.Value.Get()
		if entry.Name == name && present {
			if value != want || entry.Inherited == local {
				t.Fatalf("option %q mismatch: value %q inherited %v", name, value, entry.Inherited)
			}

			return
		}
	}

	t.Fatalf("option %q missing", name)
}

func assertChildEnvironment(
	t *testing.T,
	ctx context.Context,
	session gotmux.Session,
	want string,
) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "child-env")

	_, err := session.NewWindow(ctx, gotmux.NewWindowOptions{
		Name: "environment-probe",
		Program: gotmux.Exec(
			"sh",
			"-c",
			`printf '%s\n%s\n%s\n%s\n%s\n%s\n%s\n' "$SESH_GLOBAL" "$SESH_OVERRIDE" "${SESH_REMOVED-}" "$SESH_EMPTY" `+
				`"${SESH_TARGET_ONLY-}" "${SESH_HIDDEN-unset}" "${SESH_TARGET_ONLY_HIDDEN-unset}" > "$1"`,
			"sh",
			output,
		),
	})
	if err != nil {
		t.Fatalf("creating environment probe failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)

	var last []byte

	for {
		content, readErr := os.ReadFile(output)
		if readErr == nil {
			last = content
			if string(content) == want {
				break
			}
		}

		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			t.Fatalf("reading child environment failed: %v", readErr)
		}

		if time.Now().After(deadline) {
			t.Fatalf("child environment mismatch: got %q want %q", last, want)
		}

		time.Sleep(20 * time.Millisecond)
	}
}

func sessionIDByName(t *testing.T, manifest model.Manifest, name string) string {
	t.Helper()

	for _, session := range manifest.Sessions {
		if string(session.Name) == name {
			return session.ID
		}
	}

	t.Fatalf("session %q not found in manifest", name)

	return ""
}

func disableAutomaticRename(t *testing.T, ctx context.Context, session gotmux.Session) {
	t.Helper()

	_, links, err := session.WindowInfos(ctx)
	if err != nil {
		t.Fatalf("WindowInfos failed: %v", err)
	}

	for _, link := range links {
		options := link.Handle().Window().Options()

		if err := options.SetAutomaticRename(ctx, false); err != nil {
			t.Fatalf("disabling automatic rename failed: %v", err)
		}

		if err := options.SetAllowRename(ctx, false); err != nil {
			t.Fatalf("disabling window rename failed: %v", err)
		}
	}
}

func hasPartialRequirement(requirements []MissingRequirement, domain string) bool {
	for _, requirement := range requirements {
		if requirement.Domain == domain && requirement.Status == "partial" {
			return true
		}
	}

	return false
}

func TestExecutorLaunchesApprovedProgramOnceWithModeledEnvironment(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	marker := filepath.Join(t.TempDir(), "launched.txt")

	if err := server.Environment().Set(ctx, "SESH_LAUNCH_REMOVE", "target-value"); err != nil {
		t.Fatalf("set target launch environment: %v", err)
	}

	manifest := newIntegrationManifest()
	manifest.Source.Environment = []model.Variable{
		{Name: model.Bytes("SESH_LAUNCH_GLOBAL"), State: "set", Value: model.Bytes("global")},
		{Name: model.Bytes("SESH_LAUNCH_OVERRIDE"), State: "set", Value: model.Bytes("global")},
	}
	manifest.Sessions[0].Environment = []model.Variable{
		{Name: model.Bytes("SESH_LAUNCH_SESSION"), State: "set", Value: model.Bytes("session")},
		{Name: model.Bytes("SESH_LAUNCH_OVERRIDE"), State: "set", Value: model.Bytes("session")},
		{Name: model.Bytes("SESH_LAUNCH_REMOVE"), State: "removed"},
		{Name: model.Bytes("TERM"), State: "removed"},
		{Name: model.Bytes("COLORTERM"), State: "removed"},
	}
	manifest.Panes[0].Launch = model.Launch{
		Executable: model.Bytes("/bin/sh"),
		Arguments: []model.Bytes{
			model.Bytes("sh"),
			model.Bytes("-c"),
			model.Bytes(
				`printf '%s|%s|%s|%s|%s|%s|%s|%s|%s\n' "$SESH_LAUNCH_GLOBAL" "$SESH_LAUNCH_SESSION" ` +
					`"$SESH_LAUNCH_OVERRIDE" "$SESH_LAUNCH_SET" "${SESH_LAUNCH_REMOVE-unset}" ` +
					`"$TMUX" "$TMUX_PANE" "$TERM" "$COLORTERM" >> "$1"; exec sleep 300`,
			),
			model.Bytes("sh"),
			model.Bytes(marker),
		},
		Directory: model.Bytes("/tmp"),
		Environment: []model.Variable{
			{Name: model.Bytes("SESH_LAUNCH_SET"), State: "set", Value: model.Bytes("approved")},
			{
				Name:  model.Bytes("SESH_LAUNCH_OVERRIDE"),
				State: "set",
				Value: model.Bytes("process"),
			},
			{Name: model.Bytes("TMUX"), State: "set", Value: model.Bytes("source-tmux")},
			{Name: model.Bytes("TMUX_PANE"), State: "set", Value: model.Bytes("source-pane")},
		},
		Birth:    nil,
		Recovery: "restart",
	}

	if err := manifest.Validate(); err != nil {
		t.Fatalf("manifest validation failed: %v", err)
	}

	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitManifest(t, ctx, repoDir, manifest)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}

	defer func() { _ = repo.Close() }()

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		"approved-launch",
		generation,
		server.Endpoint().SocketPath,
		plan,
	)

	cfg := DefaultExecuteConfig()
	cfg.LaunchProcesses = true

	journal := newPlanJournal(t, ctx, repo, operation)

	report, err := NewExecutor(server, manifest, cfg).Execute(ctx, plan, journal)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	if hasPartialRequirement(report.Missing, "launch") {
		t.Fatalf("approved launch unexpectedly degraded: %+v", report.Missing)
	}

	first := waitForLaunchMarker(t, ctx, marker)
	assertLaunchMarker(t, first)

	adopted, err := NewExecutor(server, manifest, cfg).Execute(ctx, plan, journal)
	if err != nil {
		t.Fatalf("adopt confirmed execution: %v", err)
	}

	if len(adopted.Dispatched) != 0 || len(adopted.Adopted) != len(plan.Steps) {
		t.Fatalf("confirmed execution was not fully adopted: %+v", adopted)
	}

	if after := waitForLaunchMarker(t, ctx, marker); after != first {
		t.Fatalf("confirmed adoption relaunched program: before %q after %q", first, after)
	}
}

func TestExecutorUnavailableApprovedLaunchPreservesPaneAsPartial(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	manifest := newIntegrationManifest()
	manifest.Panes[0].Launch = model.Launch{
		Executable: model.Bytes(filepath.Join(t.TempDir(), "missing")),
		Arguments:  []model.Bytes{model.Bytes("missing")},
		Directory:  model.Bytes("/tmp"),
		Recovery:   "restart",
	}

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	report, err := NewExecutor(
		server,
		manifest,
		ExecuteConfig{LaunchProcesses: true},
	).Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	if !hasPartialRequirement(report.Missing, "launch") {
		t.Fatalf("unavailable approved launch was not reported partial: %+v", report.Missing)
	}

	if !slices.Contains(
		report.Missing,
		MissingRequirement{
			Domain: "launch",
			Status: "partial",
			Reason: "approved_launch_unavailable",
		},
	) {
		t.Fatalf("unavailable approved launch used an unexpected reason: %+v", report.Missing)
	}

	if len(report.SessionsCreated) != 1 {
		t.Fatalf("structural session was not preserved: %+v", report)
	}

	if _, err := server.FindSession(ctx, restoredSessionName); err != nil {
		t.Fatalf("structural session is not live after skipped launch: %v", err)
	}
}

func assertLaunchMarker(t *testing.T, marker string) {
	t.Helper()

	fields := strings.Split(strings.TrimSpace(marker), "|")
	if len(fields) != 9 {
		t.Fatalf("unexpected launch marker shape: %q", marker)
	}

	if fields[0] != "global" || fields[1] != "session" || fields[2] != "process" ||
		fields[3] != "approved" ||
		fields[4] != "unset" {
		t.Fatalf("modeled launch environment not applied: %q", marker)
	}

	if fields[5] == "" || fields[5] == "source-tmux" || fields[6] == "" ||
		fields[6] == "source-pane" {
		t.Fatalf("source tmux identities leaked into launched process: %q", marker)
	}

	if fields[7] == "" || fields[8] == "" {
		t.Fatalf("tmux terminal variables removed from launched process: %q", marker)
	}
}

func TestExecutorReportsUnsupportedCapturedApplication(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	manifest := newIntegrationManifest()
	manifest.Panes[0].Launch = model.Launch{
		Executable: model.Bytes("/usr/bin/unsupported-application"),
		Arguments:  []model.Bytes{model.Bytes("unsupported-application")},
		Directory:  model.Bytes("/tmp"),
		Recovery:   "unverified",
	}

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	report, err := NewExecutor(
		server,
		manifest,
		ExecuteConfig{LaunchProcesses: true},
	).Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	want := MissingRequirement{
		Domain: "launch",
		Status: "partial",
		Reason: "application_restart_unsupported",
	}
	if !slices.Contains(report.Missing, want) {
		t.Fatalf("unsupported captured application was silent: %+v", report.Missing)
	}

	if _, err := server.FindSession(ctx, restoredSessionName); err != nil {
		t.Fatalf("unsupported application damaged structural restore: %v", err)
	}
}

func TestExecutorLaunchesApprovedProgramInSplitPane(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	marker := filepath.Join(t.TempDir(), "split-launched.txt")
	manifest := nestedLayoutFixture()
	manifest.Panes[1].Launch = model.Launch{
		Executable: model.Bytes("/bin/sh"),
		Arguments: []model.Bytes{
			model.Bytes("sh"),
			model.Bytes("-c"),
			model.Bytes(
				`printf split > "$1"; exec sleep 300`,
			),
			model.Bytes("sh"),
			model.Bytes(marker),
		},
		Directory: model.Bytes("/tmp"),
		Recovery:  "resume",
	}

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	report, err := NewExecutor(
		server,
		manifest,
		ExecuteConfig{LaunchProcesses: true},
	).Execute(ctx, plan, newMemoryJournal())
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	if hasPartialRequirement(report.Missing, "launch") {
		t.Fatalf("approved split-pane launch unexpectedly degraded: %+v", report.Missing)
	}

	if markerContent := waitForLaunchMarker(t, ctx, marker); markerContent != "split" {
		t.Fatalf("split-pane launch marker: %q", markerContent)
	}
}

func waitForLaunchMarker(t *testing.T, ctx context.Context, path string) string {
	t.Helper()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		data, err := os.ReadFile(path)
		if err == nil && len(data) > 0 {
			return string(data)
		}

		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read launch marker: %v", err)
		}

		select {
		case <-ctx.Done():
			t.Fatalf("wait for launch marker: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestExecutorFailureRetainsCreatedAndUnrelatedSessions(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	unrelated, unrelatedLinks, unrelatedPaneInfo := setupUnrelatedLiveSession(t, ctx, server)

	manifest := newIntegrationManifest()
	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitManifest(t, ctx, repoDir, manifest)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}

	defer func() { _ = repo.Close() }()

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		"compensation-unrelated",
		generation,
		server.Endpoint().SocketPath,
		plan,
	)

	failing := plan.Steps[len(plan.Steps)-1]

	journal := newFaultJournal(newPlanJournal(t, ctx, repo, operation))
	journal.failIntent[failing.ID()] = errInjectedIntentFault

	report, err := NewExecutor(server, manifest, DefaultExecuteConfig()).Execute(ctx, plan, journal)
	if err == nil {
		t.Fatal("expected execution failure")
	}

	if len(report.SessionsCreated) != 1 {
		t.Fatalf("expected one retained created session, got %+v", report.SessionsCreated)
	}

	if _, err := server.FindSession(ctx, restoredSessionName); err != nil {
		t.Fatalf("created session must be retained after failure: %v", err)
	}

	assertUnrelatedLiveSessionIntact(t, ctx, server, unrelated, unrelatedLinks, unrelatedPaneInfo)
}

func TestExecutorFailureKeepsConfirmedObjects(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	manifest := newIntegrationManifest()
	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitManifest(t, ctx, repoDir, manifest)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}

	defer func() { _ = repo.Close() }()

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		"compensation-disabled",
		generation,
		server.Endpoint().SocketPath,
		plan,
	)

	failing := plan.Steps[len(plan.Steps)-1]

	journal := newFaultJournal(newPlanJournal(t, ctx, repo, operation))
	journal.failIntent[failing.ID()] = errInjectedIntentFault

	report, err := NewExecutor(server, manifest, DefaultExecuteConfig()).Execute(ctx, plan, journal)
	if err == nil {
		t.Fatal("expected execution failure")
	}

	if len(report.SessionsCreated) != 1 {
		t.Fatalf("expected one retained created session, got %+v", report.SessionsCreated)
	}

	if _, err := server.FindSession(ctx, restoredSessionName); err != nil {
		t.Fatalf("confirmed session must stay after failure: %v", err)
	}
}

func TestExecutorWorkingDirFallbackIsExplicitlyPartial(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	manifest := newIntegrationManifest()
	manifest.Panes[0].Directory = model.Bytes(filepath.Join(t.TempDir(), "missing-dir"))

	if err := manifest.Validate(); err != nil {
		t.Fatalf("manifest validation failed: %v", err)
	}

	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitManifest(t, ctx, repoDir, manifest)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}

	defer func() { _ = repo.Close() }()

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		"directory-fallback",
		generation,
		server.Endpoint().SocketPath,
		plan,
	)

	cfg := DefaultExecuteConfig()
	cfg.MissingWorkingDir = MissingWorkingDirLaunch

	report, err := NewExecutor(
		server,
		manifest,
		cfg,
	).Execute(ctx, plan, newPlanJournal(t, ctx, repo, operation))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	if !hasPartialRequirement(report.Missing, "directory") {
		t.Fatalf("expected an explicit partial directory classification, got %+v", report.Missing)
	}
}

func setupScopedStateSourceSession(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
) (gotmux.Session, observedScopeState) {
	t.Helper()

	source, err := server.NewSession(
		ctx,
		gotmux.NewSessionOptions{
			Name:    "state-source",
			Program: gotmux.Exec("sleep", "300"),
			Start:   gotmux.StartPolicyExistingOnly,
		},
	)
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}

	disableAutomaticRename(t, ctx, source)

	if err := source.Options().Set(ctx, "@sesh-flag", "session-value"); err != nil {
		t.Fatalf("setting session option failed: %v", err)
	}

	if err := source.Options().Set(ctx, "status-style", "fg=red"); err != nil {
		t.Fatalf("setting session style failed: %v", err)
	}

	if err := source.Environment().Set(ctx, "SESH_SCOPED_VAR", "scoped-value"); err != nil {
		t.Fatalf("setting session environment failed: %v", err)
	}

	_, links, err := source.WindowInfos(ctx)
	if err != nil || len(links) != 1 {
		t.Fatalf("WindowInfos failed: %v %v", links, err)
	}

	window := links[0].Handle().Window()
	if err := window.Options().Set(ctx, "@sesh-window", "window-value"); err != nil {
		t.Fatalf("setting window option failed: %v", err)
	}

	pane, err := window.ActivePane(ctx)
	if err != nil {
		t.Fatalf("ActivePane failed: %v", err)
	}

	if err := pane.Options().Set(ctx, "@sesh-pane", "pane-value"); err != nil {
		t.Fatalf("setting pane option failed: %v", err)
	}

	return source, readScopeState(t, ctx, source)
}

func assertTargetScopedOptionsAndEnv(
	t *testing.T,
	sourceState observedScopeState,
	targetState observedScopeState,
) {
	t.Helper()

	scopes := map[string][2]map[string]string{
		"session": {sourceState.SessionOptions, targetState.SessionOptions},
		"window":  {sourceState.WindowOptions, targetState.WindowOptions},
		"pane":    {sourceState.PaneOptions, targetState.PaneOptions},
	}

	for name, pair := range scopes {
		want, got := pair[0], pair[1]

		for key, value := range want {
			if got[key] != value {
				t.Fatalf("%s scope option %q mismatch: got %q want %q", name, key, got[key], value)
			}
		}
	}

	if got := targetState.Environment[environmentKey{name: "SESH_SCOPED_VAR"}]; got.value != "scoped-value" ||
		got.unset {
		t.Fatalf("session environment mismatch: got %+v", got)
	}
}

func setupUnrelatedLiveSession(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
) (gotmux.Session, []gotmux.WindowLinkInfo, gotmux.PaneInfo) {
	t.Helper()

	unrelated, err := server.NewSession(
		ctx,
		gotmux.NewSessionOptions{Name: "unrelated-live", Start: gotmux.StartPolicyExistingOnly},
	)
	if err != nil {
		t.Fatalf("NewSession failed: %v", err)
	}

	_, unrelatedLinks, err := unrelated.WindowInfos(ctx)
	if err != nil {
		t.Fatalf("WindowInfos failed: %v", err)
	}

	unrelatedPane, err := unrelatedLinks[0].Handle().Window().ActivePane(ctx)
	if err != nil {
		t.Fatalf("ActivePane failed: %v", err)
	}

	unrelatedPaneInfo, err := unrelatedPane.Info(ctx)
	if err != nil {
		t.Fatalf("Pane Info failed: %v", err)
	}

	return unrelated, unrelatedLinks, unrelatedPaneInfo
}

func assertUnrelatedLiveSessionIntact(
	t *testing.T,
	ctx context.Context,
	server *gotmux.Server,
	unrelated gotmux.Session,
	unrelatedLinks []gotmux.WindowLinkInfo,
	unrelatedPaneInfo gotmux.PaneInfo,
) {
	t.Helper()

	found, err := server.FindSession(ctx, "unrelated-live")
	if err != nil {
		t.Fatalf("unrelated session must survive failure: %v", err)
	}

	if found.ID() != unrelated.ID() {
		t.Fatalf("unrelated session identity changed: %v vs %v", found.ID(), unrelated.ID())
	}

	_, unrelatedLinksAfter, err := found.WindowInfos(ctx)
	if err != nil || len(unrelatedLinksAfter) != len(unrelatedLinks) {
		t.Fatalf("unrelated session links changed: %v %v", unrelatedLinksAfter, err)
	}

	unrelatedPaneAfter, err := unrelatedLinksAfter[0].Handle().Window().ActivePane(ctx)
	if err != nil {
		t.Fatalf("ActivePane failed: %v", err)
	}

	unrelatedPaneInfoAfter, err := unrelatedPaneAfter.Info(ctx)
	if err != nil {
		t.Fatalf("Pane Info failed: %v", err)
	}

	if unrelatedPaneInfoAfter.PID != unrelatedPaneInfo.PID ||
		unrelatedPaneInfoAfter.ID != unrelatedPaneInfo.ID {
		t.Fatalf("unrelated pane changed: %+v vs %+v", unrelatedPaneInfoAfter, unrelatedPaneInfo)
	}
}

func TestExecutorFailureRetainsSessionWithForeignWork(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	manifest := newIntegrationManifest()
	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitManifest(t, ctx, repoDir, manifest)

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer func() { _ = repo.Close() }()

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		"foreign-work",
		generation,
		server.Endpoint().SocketPath,
		plan,
	)

	failing := plan.Steps[len(plan.Steps)-1]

	journal := newFaultJournal(newPlanJournal(t, ctx, repo, operation))
	journal.beforeIntent = func(step Step) error {
		if step.ID() == failing.ID() {
			sess, findErr := server.FindSession(ctx, restoredSessionName)
			if findErr != nil {
				return fmt.Errorf("find session: %w", findErr)
			}

			idx := 42

			if _, winErr := sess.NewWindow(
				ctx,
				gotmux.NewWindowOptions{Name: "foreign-window", Index: &idx},
			); winErr != nil {
				return fmt.Errorf("new window: %w", winErr)
			}

			return errInjectedIntentFault
		}

		return nil
	}

	_, err = NewExecutor(server, manifest, DefaultExecuteConfig()).Execute(ctx, plan, journal)
	if err == nil {
		t.Fatal("expected execution failure")
	}

	found, err := server.FindSession(ctx, restoredSessionName)
	if err != nil {
		t.Fatalf("session containing foreign work must survive failure, got %v", err)
	}

	_, links, err := found.WindowInfos(ctx)
	if err != nil || len(links) < 2 {
		t.Fatalf("foreign window must be intact, got links: %v", links)
	}
}

type externalMutation func(context.Context, *testing.T, gotmux.Session)

func soleWindowLink(
	t *testing.T,
	ctx context.Context,
	session gotmux.Session,
) gotmux.WindowLinkInfo {
	t.Helper()

	_, links, err := session.WindowInfos(ctx)
	if err != nil || len(links) != 1 {
		t.Fatalf("WindowInfos failed: %v, links=%d", err, len(links))
	}

	return links[0]
}

func replaceSolePane(ctx context.Context, t *testing.T, session gotmux.Session) {
	t.Helper()

	pane, err := soleWindowLink(t, ctx, session).Handle().Window().ActivePane(ctx)
	if err != nil {
		t.Fatalf("ActivePane failed: %v", err)
	}

	if _, err := pane.Split(
		ctx,
		gotmux.SplitOptions{Program: gotmux.Exec("sleep", "300")},
	); err != nil {
		t.Fatalf("Split failed: %v", err)
	}

	if err := pane.Kill(ctx); err != nil {
		t.Fatalf("Kill original pane failed: %v", err)
	}
}

func replaceSoleWindow(ctx context.Context, t *testing.T, session gotmux.Session) {
	t.Helper()

	original := soleWindowLink(t, ctx, session)
	if _, err := session.NewWindow(
		ctx,
		gotmux.NewWindowOptions{Name: "replacement", Program: gotmux.Exec("sleep", "300")},
	); err != nil {
		t.Fatalf("NewWindow failed: %v", err)
	}

	if err := original.Handle().Window().Kill(ctx); err != nil {
		t.Fatalf("Kill original window failed: %v", err)
	}
}

func changeLiveProcess(ctx context.Context, t *testing.T, session gotmux.Session) {
	t.Helper()

	pane, err := soleWindowLink(t, ctx, session).Handle().Window().ActivePane(ctx)
	if err != nil {
		t.Fatalf("ActivePane failed: %v", err)
	}

	if err := pane.Respawn(
		ctx,
		gotmux.RespawnOptions{Program: gotmux.Exec("sleep", "300"), KillRunning: true},
	); err != nil {
		t.Fatalf("Respawn failed: %v", err)
	}
}

func runFailureWithExternalMutation(t *testing.T, mutate externalMutation) {
	t.Helper()

	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	manifest := newIntegrationManifest()

	plan, err := BuildPlan(manifest, []string{"s0"})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	failing := plan.Steps[len(plan.Steps)-1]
	journal := newMemoryJournal()
	journal.beforeIntent = func(step Step) error {
		if step.ID() != failing.ID() {
			return nil
		}

		session, findErr := server.FindSession(ctx, restoredSessionName)
		if findErr != nil {
			return fmt.Errorf("find restored session before external mutation: %w", findErr)
		}

		mutate(ctx, t, session)

		return errInjectedIntentFault
	}

	_, err = NewExecutor(server, manifest, DefaultExecuteConfig()).Execute(ctx, plan, journal)
	if !errors.Is(err, errInjectedIntentFault) {
		t.Fatalf("expected intent fault after external mutation, got %v", err)
	}

	if _, err := server.FindSession(ctx, restoredSessionName); err != nil {
		t.Fatalf("externally changed session must survive: %v", err)
	}
}

func TestExecutorFailureLeavesExternallyChangedSessionIntact(t *testing.T) {
	mutations := []struct {
		name   string
		mutate externalMutation
	}{
		{name: "sole pane replaced", mutate: replaceSolePane},
		{name: "sole window replaced", mutate: replaceSoleWindow},
		{name: "live process changed", mutate: changeLiveProcess},
	}

	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			runFailureWithExternalMutation(t, mutation.mutate)
		})
	}
}

func TestResumedExternallyChangedScopedStateSurfacesConflict(t *testing.T) {
	server := tmuxtest.NewServer(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	source, sourceState := setupScopedStateSourceSession(t, ctx, server)
	_ = sourceState

	obs, err := capture.Observe(ctx, server, []gotmux.SessionID{source.ID()})
	if err != nil {
		t.Fatalf("capture.Observe failed: %v", err)
	}

	repoDir := filepath.Join(t.TempDir(), "repo")
	generation := commitObservationToRepo(t, ctx, repoDir, obs)

	targetServer := tmuxtest.NewServer(t)

	plan, err := BuildPlan(obs.Manifest, []string{sessionIDByName(t, obs.Manifest, "state-source")})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}

	repo, err := store.Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer func() { _ = repo.Close() }()

	operation := registerPlanOperation(
		t,
		ctx,
		repo,
		"resume-conflict",
		generation,
		targetServer.Endpoint().SocketPath,
		plan,
	)

	report, err := NewExecutor(targetServer, obs.Manifest, DefaultExecuteConfig()).
		Execute(ctx, plan, newPlanJournal(t, ctx, repo, operation))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	if _, err := ImportScopedState(
		ctx,
		targetServer,
		plan,
		report.Receipts,
		Ownership{},
	); err != nil {
		t.Fatalf("ImportScopedState failed: %v", err)
	}

	tamperAndAssertScopedConflict(t, ctx, targetServer, plan, report.Receipts)
}

func tamperAndAssertScopedConflict(
	t *testing.T,
	ctx context.Context,
	targetServer *gotmux.Server,
	plan Plan,
	receipts map[string]string,
) {
	t.Helper()

	targetSess, err := targetServer.FindSession(ctx, "state-source")
	if err != nil {
		t.Fatalf("FindSession failed: %v", err)
	}

	if err := targetSess.Options().Set(ctx, "@sesh-flag", "external-tamper"); err != nil {
		t.Fatalf("tampering option failed: %v", err)
	}

	mismatches, err := ObserveScopedStateConflicts(ctx, targetServer, plan, receipts, Ownership{})
	if err != nil {
		t.Fatalf("ObserveScopedStateConflicts failed: %v", err)
	}

	if len(mismatches) == 0 {
		t.Fatal("expected scoped state conflict to be detected, got 0 mismatches")
	}

	found := false

	for _, m := range mismatches {
		if m.Domain == MismatchOption && m.Reason == "local_option_mismatch" {
			found = true

			break
		}
	}

	if !found {
		t.Fatalf("expected local_option_mismatch, got %+v", mismatches)
	}
}

func requireFloatingPanes(t *testing.T, server *gotmux.Server) {
	t.Helper()

	info, err := server.Probe(t.Context())
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}

	if !info.Version.AtLeast(3, 7) {
		t.Skipf("floating panes need tmux 3.7 or newer, test server runs %s", info.Version)
	}
}

func TestExecutorPreservesAbsentLastWindow(t *testing.T) {
	cases := []struct {
		name      string
		baseIndex int
		setup     func(t *testing.T, ctx context.Context, server *gotmux.Server) gotmux.Session
	}{
		{
			name:      "base-index 1 active first window with no last window",
			baseIndex: 1,
			setup: func(t *testing.T, ctx context.Context, server *gotmux.Server) gotmux.Session {
				t.Helper()

				if err := server.GlobalSessionOptions().Set(ctx, "base-index", "1"); err != nil {
					t.Fatalf("set base-index failed: %v", err)
				}

				sess, err := server.NewSession(ctx, gotmux.NewSessionOptions{
					Name:    "agent",
					Program: gotmux.Exec("sleep", "300"),
					Start:   gotmux.StartPolicyExistingOnly,
				})
				if err != nil {
					t.Fatalf("NewSession failed: %v", err)
				}

				if _, err := sess.NewWindow(ctx, gotmux.NewWindowOptions{
					Name:    "second",
					Program: gotmux.Exec("sleep", "300"),
					Select:  false,
				}); err != nil {
					t.Fatalf("NewWindow failed: %v", err)
				}

				disableAutomaticRename(t, ctx, sess)

				return sess
			},
		},
		{
			name:      "index 0 inactive with active window 1 and no last window",
			baseIndex: 0,
			setup: func(t *testing.T, ctx context.Context, server *gotmux.Server) gotmux.Session {
				t.Helper()

				sess, err := server.NewSession(ctx, gotmux.NewSessionOptions{
					Name:    "agent-zero",
					Program: gotmux.Exec("sleep", "300"),
					Start:   gotmux.StartPolicyExistingOnly,
				})
				if err != nil {
					t.Fatalf("NewSession failed: %v", err)
				}

				_, links, err := sess.WindowInfos(ctx)
				if err != nil || len(links) != 1 {
					t.Fatalf("WindowInfos failed: links=%v err=%v", links, err)
				}

				slotOne := 1
				if _, err := links[0].Handle().Move(ctx, sess, gotmux.LinkOptions{
					Index:   &slotOne,
					Select:  false,
					Replace: false,
				}); err != nil {
					t.Fatalf("Move initial window to slot 1 failed: %v", err)
				}

				slotZero := 0
				if _, err := sess.NewWindow(ctx, gotmux.NewWindowOptions{
					Name:    "inactive-zero",
					Program: gotmux.Exec("sleep", "300"),
					Index:   &slotZero,
					Select:  false,
				}); err != nil {
					t.Fatalf("NewWindow at slot 0 failed: %v", err)
				}

				disableAutomaticRename(t, ctx, sess)

				return sess
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sourceServer := tmuxtest.NewServer(t)
			targetServer := tmuxtest.NewServer(t)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			if tc.baseIndex != 0 {
				if err := targetServer.GlobalSessionOptions().
					Set(ctx, "base-index", strconv.Itoa(tc.baseIndex)); err != nil {
					t.Fatalf("set target base-index failed: %v", err)
				}
			}

			source := tc.setup(t, ctx, sourceServer)

			obs, err := capture.Observe(ctx, sourceServer, []gotmux.SessionID{source.ID()})
			if err != nil {
				t.Fatalf("capture.Observe failed: %v", err)
			}

			for _, link := range obs.Manifest.Links {
				if link.Last {
					t.Fatalf(
						"test fixture must have no last window, got links: %+v",
						obs.Manifest.Links,
					)
				}
			}

			repoDir := filepath.Join(t.TempDir(), "repo")
			generation := commitObservationToRepo(t, ctx, repoDir, obs)

			plan, err := BuildPlan(obs.Manifest, []string{obs.Manifest.Sessions[0].ID})
			if err != nil {
				t.Fatalf("BuildPlan failed: %v", err)
			}

			repo, err := store.Open(ctx, repoDir)
			if err != nil {
				t.Fatalf("store.Open failed: %v", err)
			}
			defer func() { _ = repo.Close() }()

			operation := registerPlanOperation(
				t,
				ctx,
				repo,
				"absent-last-window",
				generation,
				targetServer.Endpoint().SocketPath,
				plan,
			)

			report, err := NewExecutor(targetServer, obs.Manifest, DefaultExecuteConfig()).
				Execute(ctx, plan, newPlanJournal(t, ctx, repo, operation))
			if err != nil {
				t.Fatalf("Execute failed: %v", err)
			}

			if _, err := ImportScopedState(
				ctx,
				targetServer,
				plan,
				report.Receipts,
				Ownership{},
			); err != nil {
				t.Fatalf("ImportScopedState failed: %v", err)
			}

			verification, err := Verify(ctx, targetServer, plan, report.Receipts, Ownership{})
			if err != nil {
				t.Fatalf("Verify failed: %v", err)
			}

			if !verification.Verified {
				t.Fatalf("verification failed: %+v", verification.Mismatches)
			}
		})
	}
}
