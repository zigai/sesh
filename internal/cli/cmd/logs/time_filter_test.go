package logs

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"
)

func TestParseTimeFilterTimezoneConsistency(t *testing.T) {
	tokyo := time.FixedZone("JST", 9*3600)
	now := time.Date(2026, 9, 10, 1, 0, 0, 0, tokyo)

	utcFilter, err := parseTimeFilter("15:30", now, time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	expectedUTC := time.Date(2026, 9, 9, 15, 30, 0, 0, time.UTC)
	if !utcFilter.Equal(expectedUTC) {
		t.Fatalf("parseTimeFilter(15:30, UTC) = %s, want %s", utcFilter, expectedUTC)
	}

	localFilter, err := parseTimeFilter("00:30", now, tokyo)
	if err != nil {
		t.Fatal(err)
	}

	expectedLocal := time.Date(2026, 9, 10, 0, 30, 0, 0, tokyo)
	if !localFilter.Equal(expectedLocal) {
		t.Fatalf("parseTimeFilter(00:30, JST) = %s, want %s", localFilter, expectedLocal)
	}

	todayLocal, err := parseTimeFilter("today", now, tokyo)
	if err != nil {
		t.Fatal(err)
	}

	expectedToday := time.Date(2026, 9, 10, 0, 0, 0, 0, tokyo)
	if !todayLocal.Equal(expectedToday) {
		t.Fatalf("parseTimeFilter(today, JST) = %s, want %s", todayLocal, expectedToday)
	}

	futureClock, err := parseTimeFilter("02:00", now, tokyo)
	if err != nil {
		t.Fatal(err)
	}

	expectedYesterday := time.Date(2026, 9, 9, 2, 0, 0, 0, tokyo)
	if !futureClock.Equal(expectedYesterday) {
		t.Fatalf("parseTimeFilter(02:00, JST) = %s, want %s", futureClock, expectedYesterday)
	}
}

func TestParseHumanDurationExtendedForms(t *testing.T) {
	t.Parallel()

	cases := []struct {
		input string
		want  time.Duration
	}{
		{"15m", 15 * time.Minute},
		{"2h", 2 * time.Hour},
		{"1d", 24 * time.Hour},
		{"1w", 7 * 24 * time.Hour},
		{"1w2d3h", (9*24 + 3) * time.Hour},
		{"1.5d", 36 * time.Hour},
		{"2d30m", 48*time.Hour + 30*time.Minute},
	}

	for _, tc := range cases {
		got, err := parseHumanDuration(tc.input)
		if err != nil {
			t.Fatalf("parseHumanDuration(%q) error = %v", tc.input, err)
		}

		if got != tc.want {
			t.Fatalf("parseHumanDuration(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}

	for _, bad := range []string{"", "0s", "0m", "0h", "0.0d", "0.5ns", "-5m", "+5m", "10", "1x", "1d2", "999999d"} {
		if _, err := parseHumanDuration(bad); err == nil {
			t.Fatalf("parseHumanDuration(%q) succeeded, want error", bad)
		}
	}
}

func TestConfirmLogsClearInteractivePrompt(t *testing.T) {
	orig := isTerminalInput
	isTerminalInput = func(io.Reader) bool { return true }

	t.Cleanup(func() { isTerminalInput = orig })

	cases := []struct {
		name      string
		input     string
		wantOK    bool
		wantAbort bool
	}{
		{name: "lowercase y", input: "y\n", wantOK: true, wantAbort: false},
		{name: "uppercase YES", input: "YES\n", wantOK: true, wantAbort: false},
		{name: "default empty", input: "\n", wantOK: false, wantAbort: true},
		{name: "explicit n", input: "n\n", wantOK: false, wantAbort: true},
		{name: "eof", input: "", wantOK: false, wantAbort: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newLogsClearCommand()
			cmd.SetIn(strings.NewReader(tc.input))

			var stderr bytes.Buffer
			cmd.SetErr(&stderr)

			confirmed, err := confirmLogsClear(cmd)
			if err != nil {
				t.Fatalf("confirmLogsClear() error = %v", err)
			}

			if confirmed != tc.wantOK {
				t.Fatalf("confirmed = %v, want %v", confirmed, tc.wantOK)
			}

			if !strings.Contains(stderr.String(), "[y/N]") {
				t.Fatalf("stderr missing [y/N] prompt: %q", stderr.String())
			}

			if tc.wantAbort && !strings.Contains(stderr.String(), "Aborted.") {
				t.Fatalf("stderr missing Aborted notice: %q", stderr.String())
			}
		})
	}
}
