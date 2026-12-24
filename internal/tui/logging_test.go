package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/fields"
	"github.com/zigai/sesh/internal/session"
)

const loggingTestPrivacySentinel = "TOP_SECRET_TUI_CONTEXT_VALUE"

var (
	errLoggingTestActionFailure  = errors.New(loggingTestPrivacySentinel)
	errLoggingTestCatalogFailure = errors.New("TOP_SECRET_CATALOG_LOAD_ERROR")
	errLoggingTestAgentFailure   = errors.New("TOP_SECRET_AGENT_LOAD_ERROR")
	errLoggingTestRemoteFailure  = errors.New("TOP_SECRET_REMOTE_LOAD_ERROR")
)

type loggingTestContextKey struct{}

func loggingTestContext(output *bytes.Buffer) context.Context {
	logger := zerolog.New(output).Level(zerolog.InfoLevel).With().
		Str("command", "tui.test").
		Logger()

	return logger.WithContext(
		context.WithValue(
			context.Background(),
			loggingTestContextKey{},
			loggingTestPrivacySentinel,
		),
	)
}

func loggingTestRecords(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()

	decoder := json.NewDecoder(bytes.NewReader(output.Bytes()))
	records := make([]map[string]any, 0)

	for {
		var record map[string]any
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			return records
		} else if err != nil {
			t.Fatalf("decode TUI log record: %v", err)
		}

		if record["component"] == "tui" {
			records = append(records, record)
		}
	}
}

func loggingTestModel(t *testing.T, output *bytes.Buffer) *Model {
	t.Helper()

	deps := Dependencies{
		LoadCatalog: func(context.Context) (session.CatalogResult, error) {
			return session.CatalogResult{Status: session.CatalogStatusComplete}, nil
		},
		TmuxSessionExists:   func(context.Context, string) (bool, error) { return false, nil },
		TmuxCreateSession:   func(context.Context, string, string) error { return nil },
		TmuxActivatePane:    func(context.Context, string, string) error { return nil },
		TmuxRenameSession:   func(context.Context, string, string) error { return nil },
		TmuxKillSession:     func(context.Context, string) error { return nil },
		TmuxIsInsideTmux:    func() bool { return true },
		LoadAgentSummaries:  func(context.Context) ([]session.AgentSummary, error) { return nil, nil },
		DeleteSavedSession:  func(context.Context, string) (int, error) { return 1, nil },
		RestoreSavedSession: func(context.Context, string) error { return nil },
		GetWorkingDirectory: func() (string, error) { return "/test", nil },
		SaveModelState:      func(*session.State) error { return nil },
	}

	model, err := newModelWithTestContext(
		loggingTestContext(output),
		config.DefaultConfig(),
		testState(),
		deps,
	)
	if err != nil {
		t.Fatalf("newModelWithTestContext() error = %v", err)
	}

	t.Cleanup(func() { model.Close(t.Context()) })

	return model
}

func loggingTestWithCapturedStdStreams(t *testing.T, run func()) string {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("creating capture pipe: %v", err)
	}

	origStdout, origStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = writer, writer

	run()

	os.Stdout, os.Stderr = origStdout, origStderr

	if err := writer.Close(); err != nil {
		t.Fatalf("closing captured stream writer: %v", err)
	}

	captured, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading captured stream output: %v", err)
	}

	if err := reader.Close(); err != nil {
		t.Fatalf("closing captured stream reader: %v", err)
	}

	return string(captured)
}

func TestCustomFieldFailureLoggingIsPrivateAndIsolated(t *testing.T) {
	var logs bytes.Buffer

	model := customFieldTestModel(t, "{session_name} {custom.probe}", config.FieldCommands{
		"probe": shellFieldCommand("printf private-stdout; printf private-stderr >&2; exit 3"),
	})
	model.logger = *zerolog.Ctx(loggingTestContext(&logs))
	row := liveTestSession("$1", "private-session")
	model.SetInitialSessions([]session.Session{row})
	results := collectCustomFieldResults(model.syncCustomFields())

	captured := loggingTestWithCapturedStdStreams(t, func() {
		if _, err := fmt.Fprint(os.Stdout, "{\"value\":\"public\"}\n"); err != nil {
			t.Fatal(err)
		}

		for _, result := range results {
			model.Update(result)
		}
	})
	if captured != "{\"value\":\"public\"}\n" {
		t.Fatalf("stdout/stderr JSON changed: %q", captured)
	}

	records := loggingTestRecords(t, &logs)
	if len(records) != 1 || records[0]["status"] != "failed" ||
		records[0]["exit_code"] != float64(3) {
		t.Fatalf("failure records = %#v, want one failure with exit_code 3", records)
	}

	for _, secret := range []string{"private-stdout", "private-stderr", "private-session", loggingTestPrivacySentinel} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("logs contain private value %q", secret)
		}
	}
}

func TestCustomFieldCacheFailureIsRetainedAndCloseFlushesAcceptedValue(t *testing.T) {
	var logs bytes.Buffer

	model := customFieldTestModel(t, "{session_name} {custom.blocked}", config.FieldCommands{
		"blocked": shellFieldCommand("printf private-value"),
	})
	model.logger = *zerolog.Ctx(loggingTestContext(&logs))

	path := fields.CachePath("blocked")
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = os.RemoveAll(path)
	})

	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}

	row := liveTestSession("$1", "alpha")
	model.SetInitialSessions([]session.Session{row})

	captured := loggingTestWithCapturedStdStreams(t, func() {
		runCustomFieldCommands(t, model, model.syncCustomFields())
	})
	if captured != "" {
		t.Fatalf("cache failure wrote stdout/stderr: %q", captured)
	}

	records := loggingTestRecords(t, &logs)
	if len(records) != 1 || records[0]["status"] != "failed" {
		t.Fatalf("cache failure records = %#v, want one failure record", records)
	}

	for _, secret := range []string{"private-value", loggingTestPrivacySentinel} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("cache failure logs contain private value %q", secret)
		}
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	model.Close(t.Context())

	entries, err := fields.ReadCache(path)
	if err != nil || entries[customFieldSessionRowKey(row)].Text != "private-value" {
		t.Fatalf("accepted value after close flush = %#v, %v", entries, err)
	}

	records = loggingTestRecords(t, &logs)
	if len(records) != 2 || records[1]["status"] != "recovered" {
		t.Fatalf("successful flush logs = %#v, want one recovery after the failure", records)
	}
}

func TestLoggingKeepsRecordsOffStdStreams(t *testing.T) {
	var output bytes.Buffer

	leaked := loggingTestWithCapturedStdStreams(t, func() {
		ctx := loggingTestContext(&output)

		logTUIEvent(ctx, tuiOperationSaveState, tuiLogOutcomeSuccess)
		logTUIFailure(ctx, tuiOperationKillSession, errLoggingTestActionFailure)

		logTUIEvent(context.Background(), tuiOperationSaveState, tuiLogOutcomeSuccess)
		logTUIFailure(context.Background(), tuiOperationKillSession, errLoggingTestActionFailure)
	})

	if leaked != "" {
		t.Fatalf("logging wrote to the process streams: %q", leaked)
	}

	if records := loggingTestRecords(t, &output); len(records) != 2 {
		t.Fatalf("log record count = %d, want the two logger-bound records", len(records))
	}
}

func TestLoaderLoggingRecordsOnlyHealthTransitions(t *testing.T) {
	var output bytes.Buffer

	model := loggingTestModel(t, &output)
	deps := dependenciesForTest(model)

	deps.LoadCatalog = func(context.Context) (session.CatalogResult, error) {
		return session.CatalogResult{}, errLoggingTestCatalogFailure
	}

	if err := model.loadSessions(); !errors.Is(err, errLoggingTestCatalogFailure) {
		t.Fatalf("loadSessions() error = %v, want catalog failure", err)
	}

	if err := model.loadSessions(); !errors.Is(err, errLoggingTestCatalogFailure) {
		t.Fatalf("repeated loadSessions() error = %v, want catalog failure", err)
	}

	deps.LoadCatalog = func(context.Context) (session.CatalogResult, error) {
		return session.CatalogResult{Status: session.CatalogStatusComplete}, nil
	}

	if err := model.loadSessions(); err != nil {
		t.Fatalf("loadSessions() recovery error = %v", err)
	}

	if err := model.loadSessions(); err != nil {
		t.Fatalf("loadSessions() steady-state error = %v", err)
	}

	model.handleAgentSummaries(agentSummariesMsg{err: errLoggingTestAgentFailure})
	model.handleAgentSummaries(agentSummariesMsg{err: errLoggingTestAgentFailure})
	model.handleAgentSummaries(agentSummariesMsg{})
	model.handleAgentSummaries(agentSummariesMsg{})

	model.handleRemoteCatalog(remoteCatalogMsg{err: errLoggingTestRemoteFailure})
	model.handleRemoteCatalog(remoteCatalogMsg{err: errLoggingTestRemoteFailure})
	model.handleRemoteCatalog(remoteCatalogMsg{})
	model.handleRemoteCatalog(remoteCatalogMsg{})

	records := loggingTestRecords(t, &output)

	wantStatuses := []string{
		"failed",
		"recovered",
		"degraded",
		"recovered",
		"degraded",
		"recovered",
	}
	if len(records) != len(wantStatuses) {
		t.Fatalf("loader log count = %d, want %d: %#v", len(records), len(wantStatuses), records)
	}

	for index, status := range wantStatuses {
		if records[index]["status"] != status {
			t.Errorf("record[%d] status = %v, want %q", index, records[index]["status"], status)
		}
	}
}

func TestLoaderLoggingRecordsPartialCatalogReloadAsOneDegradation(t *testing.T) {
	var output bytes.Buffer

	model := loggingTestModel(t, &output)
	deps := dependenciesForTest(model)

	deps.LoadCatalog = func(context.Context) (session.CatalogResult, error) {
		return session.CatalogResult{
			Sessions: []session.Session{{ID: "$1", Name: "live", Kind: session.KindLive}},
			Status:   session.CatalogStatusPartial,
		}, errLoggingTestCatalogFailure
	}

	for range 2 {
		if err := model.loadSessions(); err != nil {
			t.Fatalf("partial loadSessions() error = %v, want rows applied", err)
		}
	}

	deps.LoadCatalog = func(context.Context) (session.CatalogResult, error) {
		return session.CatalogResult{Status: session.CatalogStatusComplete}, nil
	}

	if err := model.loadSessions(); err != nil {
		t.Fatalf("loadSessions() recovery error = %v", err)
	}

	records := loggingTestRecords(t, &output)
	if len(records) != 2 || records[0]["status"] != "degraded" ||
		records[1]["status"] != "recovered" {
		t.Fatalf("partial reload logs = %#v, want [degraded, recovered]", records)
	}
}

func TestSeededPopupStartupStaysPopulatedAndSilent(t *testing.T) {
	var output bytes.Buffer

	model := loggingTestModel(t, &output)
	model.mode = modePopup
	model.SetSize(80, 20)

	sessions := []session.Session{
		{ID: "$1", Name: loggingTestPrivacySentinel, Kind: session.KindLive},
	}
	model.SetInitialSessions(sessions)
	model.Init()
	updateTestModel(t, model, popupStartupDeadlineMsg{})

	view := stripANSI(viewString(model.View()))
	if !strings.Contains(view, loggingTestPrivacySentinel) ||
		strings.Contains(view, "Loading sessions...") {
		t.Fatalf("seeded popup view = %q, want populated sessions without a loading frame", view)
	}

	model.handleSessionLoadResult(sessionLoadResultMsg{
		sessions: sessions,
		status:   session.CatalogStatusComplete,
	})

	if records := loggingTestRecords(t, &output); len(records) != 0 {
		t.Fatalf("seeded popup records = %#v, want none", records)
	}
}

func TestDeferredFirstFrameLogsAfterPaintWithEndToEndBreakdown(t *testing.T) {
	var output bytes.Buffer

	model := loggingTestModel(t, &output)
	model.mode = modePopup
	model.SetSize(80, 20)
	model.SetDeferFirstFrameLog(true)
	model.SetLaunchedAt(time.Now().Add(-10 * time.Millisecond))
	model.Init()

	model.handleSessionLoadResult(sessionLoadResultMsg{
		sessions: []session.Session{{ID: "$1", Name: "alpha", Kind: session.KindLive}},
		status:   session.CatalogStatusComplete,
	})

	if records := loggingTestRecords(t, &output); len(records) != 0 {
		t.Fatalf("deferred first_frame logged before paint: %#v", records)
	}

	model.RecordFirstFramePainted(time.Now())

	records := loggingTestRecords(t, &output)
	if len(records) != 1 {
		t.Fatalf("records after paint = %#v, want 1", records)
	}

	record := records[0]
	for _, field := range []string{
		"load_ms",
		"shim_to_init_ms",
		"apply_ms",
		"render_write_ms",
		"since_launch_ms",
	} {
		if _, ok := record[field]; !ok {
			t.Errorf("first_frame record missing %q: %#v", field, record)
		}
	}
}
