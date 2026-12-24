package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/display"
	"github.com/zigai/sesh/internal/display/layout"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/tui/providers"
)

func TestGHScanSharesRepositoryBranchResultAndRetainsMinuteCache(t *testing.T) {
	calls := 0
	query := func(_ context.Context, _ ghTarget, at time.Time) (ghEntry, error) {
		calls++

		return ghEntry{
			at: at,
			pr: ghCell("#12", "", layout.StatePresent),
			ci: ghCell("passing", "success", layout.StatePresent),
		}, nil
	}
	directory := t.TempDir()
	key := ghKey{repo: directory, branch: "feature"}
	targets := []ghTarget{
		{paneID: "%1", key: key, directory: directory, hasRemote: true},
		{paneID: "%2", key: key, directory: directory, hasRemote: true},
		{paneID: "%3", key: key, directory: directory, remote: true, hasRemote: true},
	}
	at := time.Now()

	entries, rows, _ := scanGHWithQuery(t.Context(), targets, nil, nil, at, true, query)
	if got := rows["%1"][display.FieldAgentPR]; got.State != layout.StatePresent ||
		got.Text != "#12" {
		t.Fatalf("PR cell = %+v", got)
	}

	if got := rows["%2"][display.FieldAgentCI].Text; got != "passing" {
		t.Fatalf("CI cell = %q", got)
	}

	if got := rows["%3"][display.FieldAgentPR].State; got != layout.StateUnsupported {
		t.Fatalf("remote PR state = %v", got)
	}

	scanGHWithQuery(t.Context(), targets, entries, nil, at.Add(30*time.Second), true, query)

	if calls != 1 {
		t.Fatalf("gh invocations = %d, want one", calls)
	}
}

func ghTargetsForRepos(t *testing.T, count int) []ghTarget {
	t.Helper()

	directory := t.TempDir()
	targets := make([]ghTarget, 0, count)

	for index := range count {
		targets = append(targets, ghTarget{
			paneID:    "%" + strconv.Itoa(index),
			key:       ghKey{repo: "repo-" + strconv.Itoa(index), branch: "feature"},
			directory: directory,
			remote:    false,
			hasRemote: true,
		})
	}

	return targets
}

func presentGHEntry(at time.Time, number string) ghEntry {
	return ghEntry{
		at:  at,
		pr:  ghCell(number, "", layout.StatePresent),
		ci:  ghCell("passing", "success", layout.StatePresent),
		err: nil,
	}
}

func TestGHScanQueriesDistinctRepositoriesConcurrentlyWithinTheWorkerLimit(t *testing.T) {
	targets := ghTargetsForRepos(t, ghWorkerLimit*2+1)

	var (
		inFlight    atomic.Int32
		highWater   atomic.Int32
		saturated   = make(chan struct{})
		saturatedAt sync.Once
	)

	query := func(ctx context.Context, _ ghTarget, at time.Time) (ghEntry, error) {
		current := inFlight.Add(1)
		defer inFlight.Add(-1)

		for {
			seen := highWater.Load()
			if current <= seen || highWater.CompareAndSwap(seen, current) {
				break
			}
		}

		if current == ghWorkerLimit {
			saturatedAt.Do(func() { close(saturated) })
		}

		select {
		case <-saturated:
		case <-ctx.Done():
			return ghEntry{}, ctx.Err()
		}

		return presentGHEntry(at, "#1"), nil
	}

	entries, rows, outcome := scanGHWithQuery(
		t.Context(),
		targets,
		nil,
		nil,
		time.Now(),
		true,
		query,
	)

	if outcome.failure != nil {
		t.Fatalf("scan failure = %v", outcome.failure)
	}

	if got := highWater.Load(); got != ghWorkerLimit {
		t.Fatalf("peak concurrent queries = %d, want %d", got, ghWorkerLimit)
	}

	if len(entries) != len(targets) {
		t.Fatalf("cached entries = %d, want %d", len(entries), len(targets))
	}

	for _, target := range targets {
		if got := rows[target.paneID][display.FieldAgentPR].State; got != layout.StatePresent {
			t.Fatalf("%s PR state = %v, want present", target.paneID, got)
		}
	}
}

func TestGHScanReportsTheFirstFailureInTargetOrder(t *testing.T) {
	targets := ghTargetsForRepos(t, 3)
	first, last := errors.New("first repository failed"), errors.New("last repository failed")
	release := make(chan struct{})

	query := func(ctx context.Context, target ghTarget, at time.Time) (ghEntry, error) {
		switch target.key.repo {
		case "repo-0":
			select {
			case <-release:
			case <-ctx.Done():
			}

			return ghEntry{at: at}, first
		case "repo-2":
			defer close(release)

			return ghEntry{at: at}, last
		default:
			return presentGHEntry(at, "#1"), nil
		}
	}

	_, _, outcome := scanGHWithQuery(t.Context(), targets, nil, nil, time.Now(), true, query)

	if !outcome.queried || !errors.Is(outcome.failure, first) {
		t.Fatalf("outcome = %+v, want the first target's failure", outcome)
	}
}

func TestGHScanLeavesUnreachedRepositoriesPendingWhenCancelled(t *testing.T) {
	targets := ghTargetsForRepos(t, 2)
	ctx, cancel := context.WithCancel(t.Context())

	cancel()

	called := false
	query := func(context.Context, ghTarget, time.Time) (ghEntry, error) {
		called = true

		return ghEntry{}, nil
	}

	entries, rows, outcome := scanGHWithQuery(ctx, targets, nil, nil, time.Now(), true, query)

	if called || len(entries) != 0 || outcome.queried {
		t.Fatalf("canceled scan ran %v, cached %d, outcome %+v", called, len(entries), outcome)
	}

	if got := rows["%0"][display.FieldAgentPR].State; got != layout.StatePending {
		t.Fatalf("PR state = %v, want pending", got)
	}
}

func TestGHCacheSharesFreshEntriesAndBacksOffFailingRepositories(t *testing.T) {
	targets := ghTargetsForRepos(t, 2)
	cache := NewGHMetadataCache(time.Minute, 30*time.Second)
	failure := errors.New("rate limited")
	failing := true
	calls := map[string]int{}

	var callsMu sync.Mutex

	query := func(_ context.Context, target ghTarget, at time.Time) (ghEntry, error) {
		callsMu.Lock()
		calls[target.key.repo]++
		callsMu.Unlock()

		if target.key.repo == "repo-1" && failing {
			return ghEntry{
				at: at,
				pr: ghCell("", "", layout.StatePending),
				ci: ghCell("", "", layout.StatePending),
			}, failure
		}

		return presentGHEntry(at, "#"+target.key.repo[len("repo-"):]), nil
	}
	start := time.Now()

	_, _, outcome := scanGHWithQuery(t.Context(), targets, nil, cache, start, true, query)
	if !errors.Is(outcome.failure, failure) {
		t.Fatalf("first scan failure = %v", outcome.failure)
	}

	_, rows, outcome := scanGHWithQuery(
		t.Context(), targets, nil, cache, start.Add(10*time.Second), true, query,
	)
	if calls["repo-0"] != 1 || calls["repo-1"] != 1 {
		t.Fatalf("queries after a scan from a fresh model = %v, want one each", calls)
	}

	if !outcome.queried || !errors.Is(outcome.failure, failure) {
		t.Fatalf("backed-off scan outcome = %+v, want the cached failure", outcome)
	}

	if got := rows["%1"][display.FieldAgentPR].State; got != layout.StatePending {
		t.Fatalf("failing repository PR state = %v, want pending", got)
	}

	failing = false

	_, rows, outcome = scanGHWithQuery(
		t.Context(), targets, nil, cache, start.Add(31*time.Second), true, query,
	)
	if calls["repo-0"] != 1 || calls["repo-1"] != 2 {
		t.Fatalf("queries after the backoff = %v, want only the failing repository retried", calls)
	}

	if outcome.failure != nil || rows["%1"][display.FieldAgentPR].Text != "#1" {
		t.Fatalf(
			"recovered scan outcome = %+v, PR = %+v",
			outcome,
			rows["%1"][display.FieldAgentPR],
		)
	}
}

func TestGHScanKeepsTheLastKnownResultWhenARefreshFails(t *testing.T) {
	targets := ghTargetsForRepos(t, 1)
	cache := NewGHMetadataCache(time.Minute, 30*time.Second)
	start := time.Now()
	succeed := func(_ context.Context, _ ghTarget, at time.Time) (ghEntry, error) {
		return presentGHEntry(at, "#9"), nil
	}
	fail := func(_ context.Context, _ ghTarget, at time.Time) (ghEntry, error) {
		return ghEntry{
				at: at,
				pr: ghCell("", "", layout.StatePending),
				ci: ghCell("", "", layout.StatePending),
			},
			errors.New(
				"timed out",
			)
	}

	scanGHWithQuery(t.Context(), targets, nil, cache, start, true, succeed)

	_, rows, outcome := scanGHWithQuery(
		t.Context(), targets, nil, cache, start.Add(2*time.Minute), true, fail,
	)
	if outcome.failure == nil {
		t.Fatal("refresh failure not reported")
	}

	if got := rows["%0"][display.FieldAgentPR]; got.Text != "#9" ||
		got.State != layout.StatePresent {
		t.Fatalf("PR after a failed refresh = %+v, want the last known result", got)
	}
}

func TestGHModelsShareFreshEntriesThroughTheDaemonCache(t *testing.T) {
	gh := installFakeGH(t)
	cache := NewGHMetadataCache(time.Minute, 30*time.Second)
	model := newGHTestModel(t, t.Context())
	model.SetGHCache(cache)

	runGHScan(t, model)

	model.ghEntries = nil

	runGHScan(t, model)

	if calls := gh.calls(t); calls != 1 {
		t.Fatalf("gh invocations = %d, want one shared across scans", calls)
	}
}

func TestGHScanUsesCacheTTLForPreviousEntries(t *testing.T) {
	targets := ghTargetsForRepos(t, 1)
	cache := NewGHMetadataCache(5*time.Second, 2*time.Second)
	start := time.Unix(100, 0)

	calls := 0
	query := func(_ context.Context, _ ghTarget, at time.Time) (ghEntry, error) {
		calls++

		return presentGHEntry(at, "#1"), nil
	}

	entries, _, _ := scanGHWithQuery(t.Context(), targets, nil, cache, start, true, query)
	scanGHWithQuery(t.Context(), targets, entries, cache, start.Add(10*time.Second), true, query)

	if calls != 2 {
		t.Fatalf("scan calls = %d, want 2 after configured 5s cache TTL expired", calls)
	}
}

func TestGHRunsOnlyWhileTheActiveDisplayModeShowsGHFields(t *testing.T) {
	installFakeGH(t)
	model := newGHTestModel(t, t.Context())
	model.displayMode = displayModeSesh
	model.refreshDisplaySessions()

	if model.ghEnabled() {
		t.Fatal("gh enabled in a mode whose format has no gh fields")
	}

	if model.loadGHCommand() != nil || model.providerRunner.InFlight(providers.GH) {
		t.Fatal("gh scan started in a mode whose format has no gh fields")
	}

	model.displayModes = []displayMode{displayModeSesh, displayModeAgents}
	if !model.cycleDisplayMode() || model.displayMode != displayModeAgents {
		t.Fatalf("display mode = %q, want agents", model.displayMode)
	}

	if !model.ghEnabled() {
		t.Fatal("gh disabled in a mode whose format has gh fields")
	}

	model.cycleDisplayModeCommand()

	if !model.providerRunner.InFlight(providers.GH) {
		t.Fatal("switching into a gh mode did not start a scan")
	}
}

func TestGHScanReportsUnsupportedWithoutCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	_, rows, _ := scanGH(
		t.Context(),
		[]ghTarget{
			{
				paneID:    "%1",
				key:       ghKey{repo: "repo", branch: "branch"},
				directory: t.TempDir(),
				hasRemote: true,
			},
		},
		nil,
		nil,
		time.Now(),
	)
	if got := rows["%1"][display.FieldAgentCI].State; got != layout.StateUnsupported {
		t.Fatalf("CI state without gh = %v", got)
	}
}

func TestGHChecksPreferFailureThenPendingThenSuccess(t *testing.T) {
	for _, tc := range []struct {
		json string
		want string
	}{
		{json: `{"number":1,"statusCheckRollup":[{"conclusion":"SUCCESS","status":"COMPLETED"}]}`, want: "passing"},
		{json: `{"number":1,"statusCheckRollup":[{"state":"PENDING"}]}`, want: "pending"},
		{json: `{"number":1,"statusCheckRollup":[{"conclusion":"FAILURE"},{"state":"PENDING"}]}`, want: "failing"},
	} {
		var value ghPullRequest
		if err := json.Unmarshal([]byte(tc.json), &value); err != nil {
			t.Fatal(err)
		}

		if got := classifyGHChecks(value.Checks).Text; got != tc.want {
			t.Fatalf("checks %s = %q, want %q", strings.TrimSpace(tc.json), got, tc.want)
		}
	}
}

func TestGHResultsStayCachedWhenGitPollsAndSessionRefreshesArriveMidScan(t *testing.T) {
	gh := installFakeGH(t)
	model := newGHTestModel(t, t.Context())

	scan := model.loadGHCommand()
	if scan == nil {
		t.Fatal("gh scan not started")
	}

	completeGitPoll(t, model)
	model.refreshSessions()

	msg, ok := scan().(ghResultMsg)
	if !ok {
		t.Fatalf("gh scan result = %T", msg)
	}

	model.handleGH(msg)

	if got := model.providerRunner.Cell(
		providers.GH,
		"%1",
		display.FieldAgentPR,
	); got.Text != "#7" {
		t.Fatalf("PR cell after scan = %+v", got)
	}

	if next := model.loadGHCommand(); next != nil {
		if result, ok := next().(ghResultMsg); ok {
			model.handleGH(result)
		}
	}

	if calls := gh.calls(t); calls != 1 {
		t.Fatalf("gh invocations = %d, want one within the cache minute", calls)
	}
}

func TestProviderLoadsOutsideTheTickLoopDoNotAddTicks(t *testing.T) {
	installFakeGH(t)
	model := newGHTestModel(t, t.Context())

	if model.loadGHCommand() == nil {
		t.Fatal("gh scan not started")
	}

	if model.loadGHCommand() == nil {
		t.Fatal("load during a scan scheduled no tick")
	}

	for range 3 {
		if model.loadGHCommand() != nil {
			t.Fatal("load during a scan scheduled a second pending tick")
		}
	}

	if _, cmd := model.Update(ghTickMsg{}); cmd == nil {
		t.Fatal("no tick scheduled after the pending one fired")
	}
}

func TestGHFailuresLogOncePerCauseWithoutGHStderr(t *testing.T) {
	gh := installFakeGH(t)
	gh.fail(t, true)

	var logs bytes.Buffer

	ctx := zerolog.New(&logs).WithContext(t.Context())
	model := newGHTestModel(t, ctx)

	for range 2 {
		runGHScan(t, model)
		ageGHEntries(model)
	}

	gh.fail(t, false)
	runGHScan(t, model)

	if calls := gh.calls(t); calls != 3 {
		t.Fatalf("gh invocations = %d, want three", calls)
	}

	text := logs.String()
	if got := strings.Count(text, "tui provider could not be read"); got != 1 {
		t.Fatalf("failure records = %d, want one:\n%s", got, text)
	}

	if strings.Contains(text, "API rate limit exceeded") {
		t.Fatalf("failure record contains gh's stderr:\n%s", text)
	}

	if got := strings.Count(text, "tui provider recovered"); got != 1 {
		t.Fatalf("recovery records = %d, want one:\n%s", got, text)
	}
}

type fakeGH struct {
	dir string
}

func installFakeGH(t *testing.T) fakeGH {
	t.Helper()

	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo call >> " + filepath.Join(dir, "calls") + "\n" +
		"if [ -e " + filepath.Join(dir, "fail") + " ]; then\n" +
		"  echo 'GraphQL: API rate limit exceeded for user ID 1.' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"echo '[{\"number\":7,\"statusCheckRollup\":[]}]'\n"

	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	return fakeGH{dir: dir}
}

func (g fakeGH) calls(t *testing.T) int {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(g.dir, "calls"))
	if os.IsNotExist(err) {
		return 0
	}

	if err != nil {
		t.Fatal(err)
	}

	return strings.Count(string(data), "call")
}

func (g fakeGH) fail(t *testing.T, failing bool) {
	t.Helper()

	path := filepath.Join(g.dir, "fail")
	if !failing {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}

		return
	}

	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newGHTestModel(t *testing.T, ctx context.Context) *Model {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	cfg := config.DefaultConfig()
	cfg.AgentSessions.Enabled = true
	cfg.AgentSessions.PopupCounts = true
	cfg.Display.AgentsAgentFormat = "{tree}{agent_pr}{right}{status}"

	model, err := NewPopupModel(ctx, cfg, testState(), testServices(Dependencies{
		LoadAgentSummaries: func(context.Context) ([]session.AgentSummary, error) { return nil, nil },
	}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { model.Close(context.Background()) })

	model.displayMode = displayModeAgents

	directory := t.TempDir()
	model.agentGit = map[string]agentGitCacheEntry{
		directory: {GitRepo: directory, GitBranch: "feature", GitHasRemote: true},
	}
	model.applySessionRows(sessionLoadResultMsg{sessions: []session.Session{
		{
			Name:   "work",
			Kind:   session.KindLive,
			Origin: session.OriginLocal,
			Agents: []session.AgentSession{
				{PaneID: "%1", CWD: directory, Status: session.AgentStatusRunning},
			},
		},
	}, status: session.CatalogStatusComplete})

	return model
}

func completeGitPoll(t *testing.T, model *Model) {
	t.Helper()

	_, request, ok := model.providerRunner.Begin(t.Context(), providers.Git)
	if !ok {
		t.Fatal("git poll did not start")
	}

	model.handleAgentGit(agentGitResultMsg{request: request, entries: model.agentGit, err: nil})
}

func runGHScan(t *testing.T, model *Model) {
	t.Helper()

	command := model.loadGHCommand()
	if command == nil {
		t.Fatal("gh scan not started")
	}

	msg, ok := command().(ghResultMsg)
	if !ok {
		t.Fatalf("gh scan result = %T", msg)
	}

	model.handleGH(msg)
}

func ageGHEntries(model *Model) {
	for key, entry := range model.ghEntries {
		entry.at = entry.at.Add(-2 * time.Minute)
		model.ghEntries[key] = entry
	}
}
