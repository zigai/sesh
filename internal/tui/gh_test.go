package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
			pr: ghCell("#12", "", layout.Present),
			ci: ghCell("passing", "success", layout.Present),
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

	entries, rows, _ := scanGHWithQuery(t.Context(), targets, nil, at, true, query)
	if got := rows["%1"][display.FieldAgentPR]; got.State != layout.Present || got.Text != "#12" {
		t.Fatalf("PR cell = %+v", got)
	}

	if got := rows["%2"][display.FieldAgentCI].Text; got != "passing" {
		t.Fatalf("CI cell = %q", got)
	}

	if got := rows["%3"][display.FieldAgentPR].State; got != layout.Unsupported {
		t.Fatalf("remote PR state = %v", got)
	}

	scanGHWithQuery(t.Context(), targets, entries, at.Add(30*time.Second), true, query)

	if calls != 1 {
		t.Fatalf("gh invocations = %d, want one", calls)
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
		time.Now(),
	)
	if got := rows["%1"][display.FieldAgentCI].State; got != layout.Unsupported {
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
	}, status: session.StatusComplete})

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
