package tui

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/session"
)

func TestOriginCatalogAddsDistinctRowsWithoutReplacingLocalNames(t *testing.T) {
	deps := testServices(Dependencies{
		LoadCatalog: func(context.Context) (session.CatalogResult, error) {
			return session.CatalogResult{
				Sessions: []session.Session{
					{ID: "$1", Name: "work", Kind: session.KindLive, Origin: session.OriginLocal},
				},
			}, nil
		},
		LoadOriginSessions: func(context.Context) ([]session.Session, error) {
			return []session.Session{
				{
					ID:     "$1",
					Name:   "work",
					Kind:   session.KindLive,
					Origin: session.OriginBridge,
					RuntimeIdentity: session.RuntimeIdentity{
						ConnectionID:    "origin",
						ConnectionLabel: "Laptop",
					},
				},
			}, nil
		},
	})

	result := loadSessionRows(t.Context(), config.DefaultConfig(), deps)
	if result.catalogErr != nil || len(result.sessions) != 2 {
		t.Fatalf("combined rows = %#v, %v", result.sessions, result.catalogErr)
	}

	if result.sessions[0].HistoryIdentity() == result.sessions[1].HistoryIdentity() {
		t.Fatal("origin and local names collided")
	}
}

func TestInitialLocalRowsAppearBeforeOriginDiscoveryCompletes(t *testing.T) {
	releaseOrigin := make(chan struct{})
	model := loaderTestModel(t, config.DefaultConfig(), Dependencies{
		LoadCatalog: func(context.Context) (session.CatalogResult, error) {
			return session.CatalogResult{
				Sessions: []session.Session{{ID: "$1", Name: "local", Kind: session.KindLive}},
			}, nil
		},
		LoadOriginSessions: func(ctx context.Context) ([]session.Session, error) {
			select {
			case <-releaseOrigin:
				return []session.Session{
					{
						ID:     "$2",
						Name:   "origin",
						Kind:   session.KindLive,
						Origin: session.OriginBridge,
					},
				}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})

	originResult := make(chan tea.Msg, 1)
	go func() { originResult <- model.loadOriginSessionsCommand()() }()

	initial, ok := model.loadInitialSessionsCommand()().(sessionLoadResultMsg)
	if !ok {
		t.Fatal("initial session command returned no catalog")
	}

	model.handleSessionLoadResult(initial)

	if len(model.sessions) != 1 || model.sessions[0].Name != "local" {
		t.Fatalf("initial sessions = %#v, want local row", model.sessions)
	}

	close(releaseOrigin)

	select {
	case msg := <-originResult:
		origin, ok := msg.(originSessionsMsg)
		if !ok {
			t.Fatal("origin command returned no catalog")
		}

		model.handleOriginSessions(origin)
	case <-time.After(time.Second):
		t.Fatal("origin discovery did not finish")
	}

	if len(model.sessions) != 2 || model.sessions[0].Name == model.sessions[1].Name {
		t.Fatalf("completed sessions = %#v, want local and origin rows", model.sessions)
	}
}

func TestFailedOriginRefreshKeepsObservedOriginRows(t *testing.T) {
	model := newTestModel()
	origin := session.Session{
		ID:     "$2",
		Name:   "origin",
		Kind:   session.KindLive,
		Origin: session.OriginBridge,
	}
	model.handleOriginSessions(
		originSessionsMsg{rows: []session.Session{origin}, observation: 0, err: nil},
	)

	model.applySessionRows(sessionLoadResultMsg{
		sessions:      []session.Session{{ID: "$1", Name: "local", Kind: session.KindLive}},
		originQueried: true,
		originErr:     errTmuxUnavailable,
	})

	if len(model.sessions) != 2 {
		t.Fatalf("failed origin refresh removed a row: %#v", model.sessions)
	}
}

func TestOriginSwitchLogsOnlyItsFailureBoundary(t *testing.T) {
	var output bytes.Buffer

	model := loggingTestModel(t, &output)
	target := session.Session{
		ID:     "$secret",
		Name:   loggingTestPrivacySentinel,
		Origin: session.OriginBridge,
		Kind:   session.KindLive,
	}
	deps := dependenciesForTest(model)
	deps.RequestOriginSwitch = func(context.Context, session.Session) error { return errLoggingTestActionFailure }
	model.sessions = []session.Session{target}
	model.filtered = model.sessions

	leaked := loggingTestWithCapturedStdStreams(t, func() {
		trace := pressTestKey(t, model, keyCode(tea.KeyEnter))
		if len(trace.results) != 1 || trace.quit || model.Result().Action != ExitActionNone {
			t.Fatalf(
				"failed origin switch trace = %+v, result %+v",
				trace,
				model.Result(),
			)
		}
	})
	if leaked != "" {
		t.Fatal("origin boundary leaked into streams")
	}

	records := loggingTestRecords(t, &output)
	if len(records) != 1 || records[0]["status"] != "failed" {
		t.Fatalf("origin outcome records = %#v, want one failure record", records)
	}
}

func TestOriginDiscoveryDeadlinePreservesLocalCatalog(t *testing.T) {
	var expired error

	deps := testServices(Dependencies{
		LoadCatalog: func(context.Context) (session.CatalogResult, error) {
			return session.CatalogResult{
				Sessions: []session.Session{{ID: "$1", Name: "local"}},
			}, nil
		},
		LoadOriginSessions: func(ctx context.Context) ([]session.Session, error) {
			deadline, present := ctx.Deadline()
			if !present || time.Until(deadline) > originDiscoveryTimeout {
				t.Error("optional origin discovery was not bounded")
			}

			<-ctx.Done()
			expired = ctx.Err()

			return nil, ctx.Err()
		},
	})

	result := loadSessionRows(t.Context(), config.DefaultConfig(), deps)
	if !errors.Is(expired, context.DeadlineExceeded) || result.catalogErr != nil ||
		len(result.sessions) != 1 ||
		result.sessions[0].Name != "local" {
		t.Fatalf("origin timeout affected local catalog: %#v, %v", result, expired)
	}
}

func TestOriginSelectionRequestsExactIdentityBeforeDetach(t *testing.T) {
	t.Run("accepted", func(t *testing.T) { checkOriginSelectionOutcome(t, false) })
	t.Run("refused", func(t *testing.T) { checkOriginSelectionOutcome(t, true) })
}

func checkOriginSelectionOutcome(t *testing.T, refused bool) {
	t.Helper()

	target := session.Session{
		ID: "$7", Name: "notes", Kind: session.KindLive, Origin: session.OriginBridge,
		RuntimeIdentity: session.RuntimeIdentity{ConnectionID: "origin", TmuxServerPID: 123},
	}
	calls := 0
	model := newTestModelWithDeps(Dependencies{
		RequestOriginSwitch: func(_ context.Context, selected session.Session) error {
			calls++

			if selected.ID != target.ID || selected.Name != target.Name ||
				selected.RuntimeIdentity.TmuxServerPID != target.RuntimeIdentity.TmuxServerPID {
				t.Fatal("origin selection discarded observed identity")
			}

			if refused {
				return errTmuxUnavailable
			}

			return nil
		},
	})

	t.Cleanup(func() { model.Close(t.Context()) })

	model.sessions = []session.Session{target}
	model.filtered = model.sessions

	_, command := model.Update(keyCode(tea.KeyEnter))

	if calls != 0 {
		t.Fatal("origin request blocked the model update")
	}

	trace := runActionTrace(t, model, command)

	detach := model.Result().Action == ExitActionDetachOrigin
	if calls != 1 || detach == refused || trace.quit == refused {
		t.Fatalf(
			"calls = %d, detach = %t, quit = %t",
			calls,
			detach,
			trace.quit,
		)
	}

	if refused && model.statusLevel != statusError {
		t.Fatal("rejected request did not report an error")
	}
}

func TestRemoteEntryDefersSSHUntilPickerCloses(t *testing.T) {
	model := newTestModel()

	t.Cleanup(func() { model.Close(t.Context()) })

	target := session.Session{
		ID:     "$9",
		Name:   "remote",
		Kind:   session.KindLive,
		Origin: session.OriginSSH,
	}
	dependenciesForTest(model).AttachRemoteSession = func(
		context.Context,
		session.Session,
		string,
	) (tea.ExecCommand, error) {
		t.Fatal("SSH began before the picker released the terminal")
		return nil, errTmuxUnavailable
	}

	_, command := model.handleRemoteEnter(target, popupListRow{})()
	if _, ok := command().(tea.QuitMsg); !ok {
		t.Fatal("remote entry did not release the picker")
	}

	if result := model.Result(); result.Action != ExitActionAttachRemote ||
		result.Target.ID != target.ID {
		t.Fatalf("Result() = %+v, want a remote attach to %q", result, target.ID)
	}
}

func TestRemoteResumeAttachesItsPaneOnceTheSessionIsListed(t *testing.T) {
	model := newTestModel()

	t.Cleanup(func() { model.Close(t.Context()) })

	resumed := action.ResumedAgent{Item: "w1", Session: testLiveRef("$4", "api"), Pane: "%6"}
	if cmd := model.followResume(action.Peer("vps"), resumed); cmd != nil ||
		model.Result().Action != ExitActionNone {
		t.Fatalf("resume before its session is listed = %+v, want the picker open", model.Result())
	}

	row := session.Session{ID: "$4", Name: "api", Kind: session.KindLive, Origin: session.OriginSSH}
	row.RuntimeIdentity.ConnectionID = "vps"
	model.sessions = []session.Session{row}

	cmd := model.attachPendingResumeWhenListed()
	if cmd == nil {
		t.Fatal("listed remote session did not release the picker")
	}

	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("listed remote session did not quit the picker")
	}

	result := model.Result()
	if result.Action != ExitActionAttachRemote || result.Target.ID != "$4" ||
		result.Target.RuntimeIdentity.ConnectionID != "vps" || result.PaneID != "%6" {
		t.Fatalf("Result() = %+v, want a remote attach to vps $4 pane %%6", result)
	}
}

func TestOriginRowsKeepTheirOwnAgentCountsAndPositions(t *testing.T) {
	model := newTestModel()

	t.Cleanup(func() { model.Close(t.Context()) })

	model.sessions = []session.Session{{
		ID: "$1", Name: "work", Origin: session.OriginBridge, Kind: session.KindLive,
		AgentTotal: 3, AgentActive: 2, AgentWaiting: 1,
		Agents: []session.AgentSession{{PaneID: "%1", PaneLeft: 40}},
	}}
	model.applyAgentSummaries([]session.AgentSummary{{TmuxSessionID: "$1", Total: 9, Active: 9}})
	model.applyAgentPositions(
		agentPositionsMsg{ready: true, panes: []PaneLocation{{PaneID: "%1", PaneLeft: "2"}}},
	)

	row := model.sessions[0]
	if row.AgentTotal != 3 || row.AgentActive != 2 || row.AgentWaiting != 1 ||
		len(row.Agents) != 1 ||
		row.Agents[0].PaneLeft != 40 {
		t.Fatalf("origin state was overwritten by local agents: %#v", row)
	}

	if views := model.recordActiveAgentViews(); len(views) != 0 {
		t.Fatal("origin agents were recorded as active local views")
	}
}
