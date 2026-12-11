//go:build linux || darwin

package work

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestRecorderWithHistoryDoesNotFlipFlopAcrossMixedSightings(t *testing.T) {
	dir := t.TempDir()

	// An unreadable regular file causes history.Catalog.List to fail, while a valid path
	// for another sighting succeeds in the same pass.
	brokenPath := filepath.Join(dir, "broken.jsonl")
	if err := os.WriteFile(brokenPath, []byte("unreadable"), 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(brokenPath, 0o600) })

	validPath := filepath.Join(dir, "valid.jsonl")
	validBody := `{"type":"session","id":"b-valid","cwd":"/work"}` + "\n" +
		`{"type":"session_info","name":"ok"}` + "\n"

	if err := os.WriteFile(validPath, []byte(validBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer

	ctx := zerolog.New(&output).WithContext(t.Context())
	recorder := NewRecorder(Store{}, nil)

	sightings := []Sighting{
		{Harness: "pi", Conversation: "a-broken", SessionPath: brokenPath},
		{Harness: "pi", Conversation: "b-valid", SessionPath: validPath},
	}

	recorder.withHistory(ctx, sightings, emptyState())
	clear(recorder.historyTried)
	recorder.withHistory(ctx, sightings, emptyState())

	if err := os.Chmod(brokenPath, 0o600); err != nil {
		t.Fatal(err)
	}

	fixedBody := `{"type":"session","id":"a-broken","cwd":"/work"}` + "\n" +
		`{"type":"session_info","name":"fixed"}` + "\n"

	if err := os.WriteFile(brokenPath, []byte(fixedBody), 0o600); err != nil {
		t.Fatal(err)
	}

	clear(recorder.historyTried)
	recorder.withHistory(ctx, sightings, emptyState())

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
		t.Fatalf("read_transcript statuses = %v, want [degraded recovered]\nlogs:\n%s",
			statuses, output.String())
	}
}
