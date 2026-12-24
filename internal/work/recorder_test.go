//go:build linux || darwin

package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/zigai/aht/v2/pkg/aht"
	"github.com/zigai/aht/v2/pkg/history"

	"github.com/zigai/sesh/internal/task"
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

func TestRecorderWithHistoryReadsTitleFromTranscriptWithTruncatedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.jsonl")
	body := `{"type":"session","id":"c1","cwd":"/work"}` + "\n" +
		`{"type":"session_info","name":"live title"}` + "\n" +
		`{"type":"message","mess`

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer

	ctx := zerolog.New(&output).WithContext(t.Context())
	recorder := NewRecorder(Store{}, nil)

	sightings := recorder.withHistory(
		ctx,
		[]Sighting{{Harness: "pi", Conversation: "c1", SessionPath: path}},
		emptyState(),
	)

	if sightings[0].Title != "live title" {
		t.Fatalf("title = %q, want the title from the transcript", sightings[0].Title)
	}

	if strings.Contains(output.String(), "degraded") {
		t.Fatalf("unexpected degraded log:\n%s", output.String())
	}
}

func TestRecorderWithHistoryLogsSafeIssueContextForUnreadableTranscript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locked.jsonl")
	if err := os.WriteFile(path, []byte("unreadable"), 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	var output bytes.Buffer

	ctx := zerolog.New(&output).WithContext(t.Context())
	recorder := NewRecorder(Store{}, nil)

	recorder.withHistory(
		ctx,
		[]Sighting{{Harness: "pi", Conversation: "c1", SessionPath: path}},
		emptyState(),
	)

	var record map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(output.Bytes()), &record); err != nil {
		t.Fatalf("decode log %q: %v", output.String(), err)
	}

	message, _ := record["error"].(string)
	if record["status"] != "degraded" || record["error_code"] != "transcript_catalog_failed" ||
		!strings.Contains(message, history.ErrIncomplete.Error()) {
		t.Fatalf("log = %v, want degraded transcript_catalog_failed wrapping ErrIncomplete", record)
	}

	fields, _ := record["error_context"].(map[string]any)
	if fields["path"] != path || fields["reason"] == "" || fields["reason"] == nil {
		t.Fatalf("error_context = %v, want the unreadable path and a reason", fields)
	}
}

func TestConversationFromListingKeepsMatchWhenSearchIsIncomplete(t *testing.T) {
	listed := history.Result{
		Matches: []history.Match{{Conversation: history.Conversation{Title: "kept"}}},
		Issues:  []history.Issue{{Path: "/h/a.jsonl", Message: "line 3: invalid record"}},
	}

	conversation, ok, err := conversationFromListing(
		listed,
		fmt.Errorf("x: %w", history.ErrIncomplete),
	)
	if err != nil || !ok || conversation.Title != "kept" {
		t.Fatalf("got (%+v, %v, %v), want the match without an error", conversation, ok, err)
	}
}

func TestConversationFromListingFailsOnOtherErrorsEvenWithMatches(t *testing.T) {
	listed := history.Result{Matches: []history.Match{{}}}
	cause := errors.New("boom")

	_, ok, err := conversationFromListing(listed, cause)
	if ok || !errors.Is(err, cause) {
		t.Fatalf("got (%v, %v), want failure wrapping the cause", ok, err)
	}
}

func TestConversationFromListingReportsLeadingFileIssue(t *testing.T) {
	long := strings.Repeat("x", 2*maxIssueMessageBytes)
	listed := history.Result{
		Issues: []history.Issue{
			{Path: "/h/record.jsonl", Message: "line 1: invalid record", IsRecord: true},
			{Path: "/h/file.jsonl", Message: long},
		},
	}

	_, ok, err := conversationFromListing(listed, history.ErrIncomplete)
	if ok || !errors.Is(err, history.ErrIncomplete) {
		t.Fatalf("got (%v, %v), want failure wrapping ErrIncomplete", ok, err)
	}

	diagnostic, isOops := oops.AsOops(err)
	if !isOops {
		t.Fatalf("error %v carries no oops diagnostic", err)
	}

	details := diagnostic.Context()
	reason, _ := details["reason"].(string)

	if details["path"] != "/h/file.jsonl" || !strings.HasPrefix(reason, "xxx") ||
		len(reason) > maxIssueMessageBytes+len("…") {
		t.Fatalf("context = %v, want the file issue with a bounded reason", details)
	}
}

func TestConversationFromListingWithoutMatchesOrErrorIsNotFound(t *testing.T) {
	_, ok, err := conversationFromListing(history.Result{}, nil)
	if ok || err != nil {
		t.Fatalf("got (%v, %v), want not found without an error", ok, err)
	}
}

func TestRecorderWithHistorySkipsMissingTranscriptUntilItAppears(t *testing.T) {
	path := filepath.Join(t.TempDir(), "later.jsonl")

	var output bytes.Buffer

	ctx := zerolog.New(&output).WithContext(t.Context())
	recorder := NewRecorder(Store{}, nil)
	sightings := []Sighting{{Harness: "pi", Conversation: "c1", SessionPath: path}}

	got := recorder.withHistory(ctx, sightings, emptyState())
	if got[0].Title != "" || output.Len() != 0 {
		t.Fatalf(
			"missing transcript: title %q, logs %q; want neither",
			got[0].Title,
			output.String(),
		)
	}

	if len(recorder.historyTried) != 0 {
		t.Fatalf("historyTried = %v, want the missing path left untried", recorder.historyTried)
	}

	body := `{"type":"session","id":"c1","cwd":"/work"}` + "\n" +
		`{"type":"session_info","name":"arrived"}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	got = recorder.withHistory(ctx, sightings, emptyState())
	if got[0].Title != "arrived" || output.Len() != 0 {
		t.Fatalf(
			"appeared transcript: title %q, logs %q; want title and no logs",
			got[0].Title,
			output.String(),
		)
	}
}

func TestHistoryRetryAfterPermissionFix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")

	body := `{"type":"session","id":"a","cwd":"/work"}` + "\n" +
		`{"type":"session_info","name":"fixed"}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	var output bytes.Buffer

	ctx := zerolog.New(&output).WithContext(t.Context())
	recorder := NewRecorder(Store{}, nil)
	recorder.withHistory(ctx, []Sighting{
		{Harness: "pi", Conversation: "a", SessionPath: path},
	}, emptyState())

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	got := []Sighting{{Harness: "pi", Conversation: "a", SessionPath: path}}
	recorder.withHistory(ctx, got, emptyState())

	if got[0].Title != "fixed" {
		t.Fatalf("title after permission fix = %q, want %q", got[0].Title, "fixed")
	}
}

func TestRecorderRefreshesServerSocketWhenSightingsMove(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store := NewStore(filepath.Join(dir, "work.json"))

	currentSocket := "/tmp/sock-a"
	panes := func(context.Context) (task.PaneTasks, error) {
		return task.PaneTasks{Socket: currentSocket, TaskByPane: map[string]string{"%1": "t1"}}, nil
	}

	recorder := NewRecorder(store, panes)
	makeSession := func(id string, socket string, pid int, at time.Time) aht.Session {
		return aht.Session{
			ID:            id,
			Harness:       "codex",
			SessionID:     id,
			ResumeCommand: []string{"codex", "resume", id},
			CWD:           "/tmp",
			Liveness:      aht.Live{Activity: aht.ActivityIdle},
			Location: aht.Location{
				Kind:     aht.MultiplexerTmux,
				ServerID: socket,
				PaneID:   "%1",
				PanePID:  pid,
			},
			ActivityChangedAt: at,
		}
	}

	if err := recorder.Record(
		t.Context(),
		[]aht.Session{makeSession("conv-1", "/tmp/sock-a", 101, time.Unix(10, 0))},
	); err != nil {
		t.Fatalf("first Record: %v", err)
	}

	currentSocket = "/tmp/sock-b"

	if err := recorder.Record(
		t.Context(),
		[]aht.Session{makeSession("conv-2", "/tmp/sock-b", 202, time.Unix(20, 0))},
	); err != nil {
		t.Fatalf("second Record: %v", err)
	}

	loaded, err := store.Load(t.Context())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if len(loaded.Items) != 2 {
		t.Fatalf("got %d work items after socket change, want 2", len(loaded.Items))
	}
}
