//go:build linux || darwin

package logging

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"
)

func TestBackgroundSinkSetLevelReachesLoggersDerivedBeforeTheChange(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sesh.log")
	sink := OpenBackground(path)
	derived := sink.Logger().With().Str("scope", "derived").Logger()

	derived.Debug().Msg("debug at info")
	sink.SetLevel(zerolog.DebugLevel)
	derived.Debug().Msg("debug after raise")

	if err := sink.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	_, records := readJSONLines(t, path)
	if len(records) != 1 || recordString(t, records[0], "message") != "debug after raise" {
		t.Fatalf("records = %v, want only the debug record written after the raise", records)
	}
}

func TestBackgroundSinkStopsQueueingAfterOpenFails(t *testing.T) {
	t.Parallel()

	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	sink := OpenBackground(filepath.Join(parent, "sesh.log"))
	<-sink.done

	logger := sink.Logger()
	logger.Info().Msg("after failed open")

	sink.mu.Lock()
	queued := len(sink.queued)
	sink.mu.Unlock()

	if queued != 0 {
		t.Fatalf("queued records after failed open = %d, want 0", queued)
	}

	if err := sink.Close(); !errors.Is(err, ErrLogPathNotRegular) {
		t.Fatalf("Close() error = %v, want %v", err, ErrLogPathNotRegular)
	}
}

func TestBackgroundSinkDropsRecordsBeyondQueueLimitAndReportsThem(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sesh.log")

	lockFile, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, logFileMode)
	if err != nil {
		t.Fatalf("OpenFile() error = %v", err)
	}
	defer func() {
		_ = lockFile.Close()
	}()

	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX); err != nil {
		t.Fatalf("Flock() error = %v", err)
	}

	sink := OpenBackground(path)
	logger := sink.Logger()

	const overflow = 3
	for range maxBackgroundQueueRecords + overflow {
		logger.Info().Msg("queued while the log is locked")
	}

	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_UN); err != nil {
		t.Fatalf("Flock(unlock) error = %v", err)
	}

	if err := sink.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	_, records := readJSONLines(t, path)
	if got, want := len(records), maxBackgroundQueueRecords+1; got != want {
		t.Fatalf("record count = %d, want %d", got, want)
	}

	summary := records[len(records)-1]
	if got := recordString(t, summary, "level"); got != "warn" {
		t.Errorf("summary level = %q, want warn", got)
	}

	if got := summary["dropped_records"]; got != float64(overflow) {
		t.Errorf("dropped_records = %v, want %d", got, overflow)
	}
}

func TestBackgroundSinkDropsRecordsBeyondQueueByteBudget(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sesh.log")

	lockFile, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, logFileMode)
	if err != nil {
		t.Fatalf("OpenFile() error = %v", err)
	}
	defer func() {
		_ = lockFile.Close()
	}()

	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX); err != nil {
		t.Fatalf("Flock() error = %v", err)
	}

	sink := OpenBackground(path)
	logger := sink.Logger()

	const total = 12

	payload := strings.Repeat("x", 1<<20)
	for range total {
		logger.Info().Str("payload", payload).Msg("large record")
	}

	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_UN); err != nil {
		t.Fatalf("Flock(unlock) error = %v", err)
	}

	if err := sink.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	data, records := readJSONLines(t, path)
	kept := len(records) - 1
	recordBytes := bytes.IndexByte(data, '\n') + 1

	if kept*recordBytes > maxBackgroundQueueBytes ||
		(kept+1)*recordBytes <= maxBackgroundQueueBytes {
		t.Fatalf(
			"kept %d records of %d bytes, want as many as fit in %d bytes",
			kept,
			recordBytes,
			maxBackgroundQueueBytes,
		)
	}

	if got := records[kept]["dropped_records"]; got != float64(total-kept) {
		t.Fatalf("dropped_records = %v, want %d", got, total-kept)
	}
}
