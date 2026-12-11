package autosave

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/zigai/sesh/internal/automation"
)

func TestStartupWarnsWhenThePreviousBootEndedWithoutAFinalSaveOrCannotBeChecked(t *testing.T) {
	t.Parallel()

	const boot = int64(1_000_000)

	tests := []struct {
		name      string
		lastSaved int64
		finalSave int64
		status    string
		wantWarn  string
	}{
		{"no save recorded", 0, 0, "missing", ""},
		{"saved since this boot", boot + 60, 0, "missing", ""},
		{"final save after the last save", boot - 600, boot - 300, "written", ""},
		{
			"final save older than the last save",
			boot - 600,
			boot - 9000,
			"written",
			reasonFinalSaveMissing,
		},
		{"no final save ever", boot - 600, 0, "missing", reasonFinalSaveMissing},
		{"final save status unreadable", boot - 600, 0, "corrupt", reasonFinalSaveUnverifiable},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			statusPath := finalSaveStatusFixture(t, tc.status, tc.finalSave)
			markerPath := filepath.Join(t.TempDir(), "state", "unsaved-shutdown.json")

			var logs bytes.Buffer

			ctx := zerolog.New(&logs).WithContext(t.Context())
			reportUnsavedShutdown(ctx, statusPath, markerPath, tc.lastSaved, boot)

			if tc.wantWarn == "" {
				if logs.Len() != 0 {
					t.Fatalf("unexpected record: %s", logs.Bytes())
				}

				return
			}

			if tc.wantWarn == reasonFinalSaveUnverifiable {
				if !bytes.Contains(logs.Bytes(), []byte(`"reason":"final_save_unverifiable"`)) ||
					!bytes.Contains(logs.Bytes(), []byte(`"error":`)) {
					t.Fatalf("unverifiable final save record = %s", logs.Bytes())
				}

				return
			}

			assertUnsavedShutdownRecord(t, logs.Bytes(), boot-tc.lastSaved)
		})
	}
}

func TestUnsavedShutdownIsReportedOncePerBoot(t *testing.T) {
	t.Parallel()

	const boot = int64(1_000_000)

	statusPath := finalSaveStatusFixture(t, "missing", 0)
	markerPath := filepath.Join(t.TempDir(), "state", "unsaved-shutdown.json")

	report := func(bootUnix int64) []byte {
		var logs bytes.Buffer

		ctx := zerolog.New(&logs).WithContext(t.Context())
		reportUnsavedShutdown(ctx, statusPath, markerPath, boot-600, bootUnix)

		return logs.Bytes()
	}

	assertUnsavedShutdownRecord(t, report(boot), 600)

	if again := report(boot); len(again) != 0 {
		t.Fatalf("a retried startup restore in the same boot must stay silent: %s", again)
	}

	assertUnsavedShutdownRecord(t, report(boot+3600), 4200)
}

func TestFilteredUnsavedShutdownWarningLeavesTheBootUnreported(t *testing.T) {
	t.Parallel()

	const boot = int64(1_000_000)

	statusPath := finalSaveStatusFixture(t, "missing", 0)
	markerPath := filepath.Join(t.TempDir(), "state", "unsaved-shutdown.json")

	report := func(level zerolog.Level) []byte {
		var logs bytes.Buffer

		ctx := zerolog.New(&logs).Level(level).WithContext(t.Context())
		reportUnsavedShutdown(ctx, statusPath, markerPath, boot-600, boot)

		return logs.Bytes()
	}

	if filtered := report(zerolog.ErrorLevel); len(filtered) != 0 {
		t.Fatalf("an error-level run must not write the warning: %s", filtered)
	}

	assertUnsavedShutdownRecord(t, report(zerolog.InfoLevel), 600)
}

func TestUnreadableUnsavedShutdownMarkerStillWarnsAndIsReplaced(t *testing.T) {
	t.Parallel()

	const boot = int64(1_000_000)

	statusPath := finalSaveStatusFixture(t, "missing", 0)
	markerPath := filepath.Join(t.TempDir(), "unsaved-shutdown.json")

	if err := os.WriteFile(markerPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer

	ctx := zerolog.New(&logs).WithContext(t.Context())
	reportUnsavedShutdown(ctx, statusPath, markerPath, boot-600, boot)

	if !bytes.Contains(logs.Bytes(), []byte(`"reason":"episode_marker_failed"`)) ||
		!bytes.Contains(logs.Bytes(), []byte(`"reason":"final_save_missing"`)) {
		t.Fatalf("an unreadable marker must be reported along with the missing final save: %s",
			logs.Bytes())
	}

	logs.Reset()
	reportUnsavedShutdown(ctx, statusPath, markerPath, boot-600, boot)

	if logs.Len() != 0 {
		t.Fatalf("the replaced marker must hold the episode: %s", logs.Bytes())
	}
}

func finalSaveStatusFixture(t *testing.T, kind string, completedAt int64) string {
	t.Helper()

	statusPath := filepath.Join(t.TempDir(), "SECRET_STATUS_DIR", "final.json")
	if err := os.MkdirAll(filepath.Dir(statusPath), 0o700); err != nil {
		t.Fatal(err)
	}

	switch kind {
	case "written":
		status := automation.FinalSaveStatus{
			Result:          automation.FinalSaveSaved,
			CompletedAtUnix: completedAt,
		}
		if err := automation.WriteFinalSaveStatus(statusPath, status); err != nil {
			t.Fatal(err)
		}
	case "corrupt":
		if err := os.WriteFile(statusPath, []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return statusPath
}

func assertUnsavedShutdownRecord(t *testing.T, data []byte, wantGap int64) {
	t.Helper()

	lines := bytes.Split(bytes.TrimSpace(data), []byte{'\n'})
	if len(lines) != 1 {
		t.Fatalf("records = %d, want 1: %s", len(lines), data)
	}

	if strings.Contains(string(data), "SECRET_STATUS_DIR") {
		t.Fatalf("record leaks the status path: %s", data)
	}

	var record map[string]any
	if err := json.Unmarshal(lines[0], &record); err != nil {
		t.Fatal(err)
	}

	want := map[string]any{
		"level": "warn", "component": "snapshot", "operation": "final-save", "status": "degraded",
		"reason": reasonFinalSaveMissing, "last_save_before_boot_s": float64(wantGap),
		"message": "previous shutdown left no final save",
	}
	if len(record) != len(want) {
		t.Fatalf("record fields = %v, want %v", record, want)
	}

	for key, value := range want {
		if record[key] != value {
			t.Fatalf("%s = %v, want %v: %s", key, record[key], value, lines[0])
		}
	}
}
