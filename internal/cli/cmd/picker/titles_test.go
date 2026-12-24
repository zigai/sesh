//go:build linux || darwin

package picker

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/zigai/aht/v2/pkg/aht"
	"github.com/zigai/aht/v2/pkg/registry"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/session"
)

func TestTitleLookupPreservesNativeIdentityWithCurrentSchema(t *testing.T) {
	t.Parallel()

	agent := agents.AgentSession{
		ID: "rediscovered-agent", Harness: string(aht.HarnessClaude),
		HarnessSessionID: "native-conversation", SessionPath: "/sessions/native-conversation.jsonl",
	}

	lookup, ok := titleLookupSession(agent)
	if !ok {
		t.Fatal("native identity must enable title lookup")
	}

	if lookup.SchemaVersion != registry.StoreSchemaVersion ||
		lookup.SessionID != agent.HarnessSessionID || lookup.SessionPath != agent.SessionPath {
		t.Fatalf("title lookup lost current schema or native identity: %#v", lookup)
	}
}

func TestSaveSessionTitlesAndNamesReturnStableErrorsAcrossRetries(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	titleTarget := filepath.Join(dir, "titles-dir")
	nameTarget := filepath.Join(dir, "names-dir")

	if err := os.Mkdir(titleTarget, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(nameTarget, 0o700); err != nil {
		t.Fatal(err)
	}

	firstTitle := saveSessionTitles(titleTarget, map[string]titleState{"k": {title: "a"}})
	secondTitle := saveSessionTitles(titleTarget, map[string]titleState{"k": {title: "b"}})

	if firstTitle == nil || secondTitle == nil || firstTitle.Error() != secondTitle.Error() {
		t.Fatalf("saveSessionTitles() errors = (%v, %v), want identical non-nil errors",
			firstTitle, secondTitle)
	}

	firstName := saveSessionNames(nameTarget, map[string]sessionNameState{"k": {stamped: true}})
	secondName := saveSessionNames(nameTarget, map[string]sessionNameState{"k": {stamped: true}})

	if firstName == nil || secondName == nil || firstName.Error() != secondName.Error() {
		t.Fatalf("saveSessionNames() errors = (%v, %v), want identical non-nil errors",
			firstName, secondName)
	}
}

func TestTranscriptNameCacheDeduplicatesSaveFailures(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	blocker := filepath.Join(runtimeDir, sessionNamesFile)
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}

	transcript := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(
		transcript,
		[]byte(`{"type":"session_info","name":"alpha"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer

	ctx := zerolog.New(&output).WithContext(t.Context())
	cache := &transcriptNameCache{}
	summaries := []session.AgentSummary{{
		Agents: []session.AgentSession{{
			Harness:     string(aht.HarnessPi),
			SessionPath: transcript,
		}},
	}}

	cache.annotateInventory(ctx, summaries)

	if err := os.WriteFile(
		transcript,
		[]byte(
			`{"type":"session_info","name":"alpha"}`+"\n"+`{"type":"session_info","name":"beta"}`+"\n",
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	cache.annotateInventory(ctx, summaries)

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		transcript,
		[]byte(`{"type":"session_info","name":"gamma"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	cache.annotateInventory(ctx, summaries)

	var statuses []string

	for line := range strings.SplitSeq(strings.TrimSpace(output.String()), "\n") {
		if line == "" {
			continue
		}

		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}

		status, _ := record["status"].(string)
		statuses = append(statuses, status)
	}

	if len(statuses) != 2 || statuses[0] != "degraded" || statuses[1] != "recovered" {
		t.Fatalf("save_session_names statuses = %v, want [degraded recovered]", statuses)
	}
}

func TestDaemonTitleRefresherPublishesUpdatesWithoutBlockingFirstFrame(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	transcript := filepath.Join(t.TempDir(), "omp.jsonl")

	initial := `{"type":"title","title":"Initial title"}` + "\n" +
		`{"type":"session","id":"omp-1"}` + "\n"
	if err := os.WriteFile(transcript, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	observed := []agents.AgentSession{{
		ID:               "omp-reg",
		Harness:          string(aht.HarnessOmp),
		HarnessSessionID: "omp-1",
		SessionPath:      transcript,
		SessionID:        "$1",
		SessionName:      "work",
		PaneID:           "%1",
	}}

	cache := newDaemonCache(app.Workspace{Config: config.DefaultConfig()}, "", true, nil)

	refresherCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		cache.runTitleRefresher(refresherCtx)
	}()

	defer func() {
		cancel()
		<-done
	}()

	updates, unsubscribe := cache.subscribeAgents()
	defer unsubscribe()

	// Seed agent state, which kicks off an async title refresh.
	cache.setAgentsWithRev(5, observed)

	first := <-updates
	if first.revision != 5 {
		t.Fatalf("initial revision = %d, want 5", first.revision)
	}

	var refreshed agentWatchEvent
	select {
	case refreshed = <-updates:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async title refresh broadcast")
	}

	if refreshed.revision <= first.revision {
		t.Fatalf("refreshed revision = %d, want > %d", refreshed.revision, first.revision)
	}

	summaries := agentSummaries(refreshed.observed)
	cache.titles.applyCached(refreshed.observed, summaries)

	if got := summaries[0].Agents[0].HarnessSession; got != "Initial title" {
		t.Fatalf("cached title after refresh = %q, want %q", got, "Initial title")
	}

	// Updating the transcript with the same title must not broadcast a redundant revision.
	if err := os.WriteFile(
		transcript,
		[]byte(
			`{"type":"title","title":"Initial title"}`+"\n"+
				`{"type":"session","id":"omp-1"}`+"\n"+
				`{"type":"message","text":"more output"}`+"\n",
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	cache.requestTitleRefresh()

	select {
	case extra := <-updates:
		t.Fatalf("unexpected broadcast for unchanged title: rev=%d", extra.revision)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestTitleCacheRefreshesPathlessAndDatabaseBackedTitles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	agyDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", filepath.Join(agyDir, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.ExecContext(
		t.Context(),
		"CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '')",
	); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(
		t.Context(),
		"INSERT INTO conversation_summaries VALUES('agy-conv-1', 'Initial Agy Title')",
	); err != nil {
		t.Fatal(err)
	}

	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(codexDir, "session_index.jsonl"),
		[]byte(`{"id":"codex-conv-1","thread_name":"Initial Codex Title"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	observed := []agents.AgentSession{
		{
			ID:               "agy-reg",
			Harness:          string(aht.HarnessAgy),
			HarnessSessionID: "agy-conv-1",
			SessionPath:      "",
			SessionID:        "$1",
			SessionName:      "work",
			PaneID:           "%1",
		},
		{
			ID:               "codex-reg",
			Harness:          string(aht.HarnessCodex),
			HarnessSessionID: "codex-conv-1",
			SessionPath:      "",
			SessionID:        "$1",
			SessionName:      "work",
			PaneID:           "%2",
		},
	}

	cache := &titleCache{}
	if !cache.refresh(t.Context(), observed) {
		t.Fatal("refresh() = false, want true when pathless titles are first loaded")
	}

	summaries := agentSummaries(observed)
	cache.applyCached(observed, summaries)

	if got := summaries[0].Agents[0].HarnessSession; got != "Initial Agy Title" {
		t.Fatalf("agy title = %q, want %q", got, "Initial Agy Title")
	}

	if got := summaries[0].Agents[1].HarnessSession; got != "Initial Codex Title" {
		t.Fatalf("codex title = %q, want %q", got, "Initial Codex Title")
	}

	// Once a native hook populates SessionPath, cached agy titles must still apply without flicker.
	observed[0].SessionPath = filepath.Join(home, "transcript_full.jsonl")
	summaries = agentSummaries(observed)
	cache.applyCached(observed, summaries)

	if got := summaries[0].Agents[0].HarnessSession; got != "Initial Agy Title" {
		t.Fatalf("agy title after SessionPath populated = %q, want %q", got, "Initial Agy Title")
	}

	// Database renames must be picked up once the TTL expires.
	if _, err := db.ExecContext(
		t.Context(),
		"UPDATE conversation_summaries SET title='Renamed Agy Title' WHERE conversation_id='agy-conv-1'",
	); err != nil {
		t.Fatal(err)
	}

	agyKey := ttlTitleKey(aht.Session{Harness: aht.HarnessAgy, SessionID: "agy-conv-1"})

	cache.cacheMu.Lock()
	entry := cache.ttlCache[agyKey]
	entry.fetchedAt = time.Now().Add(-dynamicTitleTTL - time.Second)
	cache.ttlCache[agyKey] = entry
	cache.cacheMu.Unlock()

	if !cache.refresh(t.Context(), observed) {
		t.Fatal("refresh() = false, want true after database title rename")
	}

	summaries = agentSummaries(observed)
	cache.applyCached(observed, summaries)

	if got := summaries[0].Agents[0].HarnessSession; got != "Renamed Agy Title" {
		t.Fatalf("renamed agy title = %q, want %q", got, "Renamed Agy Title")
	}
}
