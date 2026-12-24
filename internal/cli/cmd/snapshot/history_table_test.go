package snapshot

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zigai/sesh/internal/snapshot/store"
	"github.com/zigai/sesh/internal/testsupport/snapfixture"
)

func renderHistoryForTest(t *testing.T, repoPath string, args ...string) string {
	t.Helper()

	repo, err := store.Open(t.Context(), repoPath)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = repo.Close() }()

	catalog, err := repo.ReadCatalog(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	cmd := newSnapshotHistoryCommand()
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	cmd.SetOut(&stdout)

	if err := renderHistoryTable(
		cmd,
		loadHistoryEntries(t.Context(), repo, catalog, historyLimit(cmd)),
		len(catalog.Attempts),
		false,
	); err != nil {
		t.Fatal(err)
	}

	return stdout.String()
}

func TestHistoryShowsSavesInPlainWordsAndWhichOneRestoreUses(t *testing.T) {
	t.Parallel()

	repoPath := filepath.Join(t.TempDir(), "repository")
	snapfixture.CommitOneSession(t, repoPath)

	repo, err := store.Open(t.Context(), repoPath)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := repo.Begin(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	out := renderHistoryForTest(t, repoPath)

	for _, want := range []string{
		"Saved", "Result", "Sessions", "unfinished", "saved", "yes",
		"The latest save did not finish; restore uses the newest saved generation (Current).",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("history is missing %q:\n%s", want, out)
		}
	}

	for _, internal := range []string{"parity_incomplete", "incomplete", "capture_pending"} {
		if strings.Contains(out, internal) {
			t.Fatalf("history must not show the internal state %q:\n%s", internal, out)
		}
	}
}

func TestHistoryShowsOnlyTheNewestAttemptsUnlessAskedForAll(t *testing.T) {
	t.Parallel()

	repoPath := filepath.Join(t.TempDir(), "repository")
	for range 3 {
		snapfixture.CommitOneSession(t, repoPath)
	}

	limited := renderHistoryForTest(t, repoPath, "--limit", "2")
	if !strings.Contains(
		limited,
		"Showing the newest 2 of 3 save attempts; --all shows every one.",
	) {
		t.Fatalf("a limited history must say how much it hides:\n%s", limited)
	}

	if all := renderHistoryForTest(
		t,
		repoPath,
		"--all",
	); strings.Contains(
		all,
		"Showing the newest",
	) {
		t.Fatalf("--all must show every attempt:\n%s", all)
	}
}

func TestHistoryJSONHonorsLimitAllAndFinishedAt(t *testing.T) {
	t.Parallel()

	repoPath := filepath.Join(t.TempDir(), "repository")
	for range 3 {
		snapfixture.CommitOneSession(t, repoPath)
	}

	limited := renderHistoryJSONForTest(t, repoPath, "--limit", "2")
	if len(limited.Result.Attempts) != 2 || len(limited.Result.Generations) != 2 {
		t.Fatalf("limited JSON returned %d attempts / %d generations, want 2/2",
			len(limited.Result.Attempts), len(limited.Result.Generations))
	}

	for _, attempt := range limited.Result.Attempts {
		if attempt.FinishedAt == "" {
			t.Fatalf("limited attempt %s omitted finishedAt", attempt.ID)
		}
	}

	for _, gen := range limited.Result.Generations {
		if gen.FinishedAt == "" {
			t.Fatalf("limited generation %s omitted finishedAt", gen.ID)
		}
	}

	all := renderHistoryJSONForTest(t, repoPath, "--all")
	if len(all.Result.Attempts) != 3 || len(all.Result.Generations) != 3 {
		t.Fatalf("--all JSON returned %d attempts / %d generations, want 3/3",
			len(all.Result.Attempts), len(all.Result.Generations))
	}
}

func renderHistoryJSONForTest(
	t *testing.T,
	repoPath string,
	args ...string,
) struct {
	OK     bool              `json:"ok"`
	Result HistoryResultJSON `json:"result"`
} {
	t.Helper()

	repo, err := store.Open(t.Context(), repoPath)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = repo.Close() }()

	catalog, err := repo.ReadCatalog(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	cmd := newSnapshotHistoryCommand()
	if err := cmd.ParseFlags(append(args, "--json")); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetContext(t.Context())

	entries := loadHistoryEntries(t.Context(), repo, catalog, historyLimit(cmd))
	if err := renderHistoryJSON(cmd, catalog, entries); err != nil {
		t.Fatal(err)
	}

	var out struct {
		OK     bool              `json:"ok"`
		Result HistoryResultJSON `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatal(err)
	}

	return out
}
