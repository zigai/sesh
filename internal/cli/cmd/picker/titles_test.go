//go:build linux || darwin

package picker

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/zigai/aht/v2/pkg/aht"
	"github.com/zigai/aht/v2/pkg/registry"

	"github.com/zigai/sesh/internal/agents"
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
