//go:build linux || darwin

package picker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/zigai/aht/v2/pkg/aht"
	"github.com/zigai/aht/v2/pkg/registry"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/tui"
)

func TestPickerServicesLoadAndWatchPiConversationNames(t *testing.T) {
	dir := t.TempDir()
	transcript := filepath.Join(dir, "conversation.jsonl")
	writePickerNameFixture(t, transcript, `{"type":"session_info","name":"Loaded name"}`+"\n")

	statePath := filepath.Join(dir, "state.json")
	now := time.Now().UTC()
	identity := registry.ProcessIdentity{PID: 42, StartIdentity: "fixture:42"}
	agent := aht.Session{
		SchemaVersion: 4,
		ID:            "registry-id", Harness: aht.HarnessPi,
		Incarnation: registry.Incarnation{
			State: registry.IncarnationLive, Process: identity,
			EvidenceAt: now, TransitionAt: now,
		},
		Liveness:  aht.Live{Activity: aht.ActivityIdle},
		SessionID: "native-resume-id", SessionPath: transcript, Process: &identity,
		ResumeCommand: []string{"pi", "--resume", "native-resume-id"},
		Location: aht.Location{
			Kind:        aht.MultiplexerTmux,
			ServerID:    "/tmp/tmux.sock",
			SessionID:   "$1",
			SessionName: "workspace",
			PaneID:      "%1",
			PanePID:     42,
		},
		Observations: registry.Observations{Native: &registry.NativeObservation{
			Process:    identity,
			Attributes: map[string]string{"aht_interaction_mode": "tui"},
			ObservedAt: now,
		}},
		CreatedAt: now, UpdatedAt: now, PresenceChangedAt: now, ActivityChangedAt: now,
	}
	writePickerAgentRegistry(t, statePath, agent)

	services := &services{agentStore: agents.NewAHTStore(statePath)}

	snapshot, err := services.LoadAgentSummaries(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	summaries := snapshot.Summaries

	assertPickerServiceName(t, summaries, "Loaded name")
	appendPickerNameFixture(t, transcript, `{"type":"session_info","name":"Watched name"}`+"\n")

	store := services.agentStore
	services.agentStore = nameWatchSource{sessions: []aht.Session{agent}}

	published := 0

	err = services.WatchAgentSummaries(
		t.Context(),
		func(_ uint64, snapshot tui.AgentSnapshot, publishErr error) error {
			if publishErr != nil {
				return publishErr
			}

			summaries := snapshot.Summaries

			want := "Watched name"
			if published > 0 {
				want = "Later name"
			}

			assertPickerServiceName(t, summaries, want)

			published++

			appendPickerNameFixture(
				t,
				transcript,
				`{"type":"session_info","name":"Later name"}`+"\n",
			)

			return nil
		},
	)
	if err != nil || published != 2 {
		t.Fatalf("watch result: published=%d err=%v", published, err)
	}

	stored, err := store.List(t.Context(), aht.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(stored) != 1 || stored[0].SessionID != "native-resume-id" ||
		stored[0].ResumeCommand[2] != "native-resume-id" {
		t.Fatalf("native resume metadata changed: %#v", stored)
	}

	if services.sessionNames.cache[transcript].offset == 0 {
		t.Fatal("picker did not retain transcript progress between load and watch")
	}
}

func TestPickerServicesLoadAndWatchClaudeNativeTitles(t *testing.T) {
	transcript := filepath.Join(t.TempDir(), "claude.jsonl")
	writePickerNameFixture(
		t,
		transcript,
		`{"type":"ai-title","sessionId":"claude-native","aiTitle":"Generated title"}`+"\n",
	)

	now := time.Now().UTC()
	source := nameWatchSource{sessions: []aht.Session{{
		SchemaVersion: 4,
		Incarnation: registry.Incarnation{
			State:      registry.IncarnationLive,
			EvidenceAt: now, TransitionAt: now,
		},
		ID:            "claude-registry",
		Harness:       aht.HarnessClaude,
		Liveness:      aht.Live{Activity: aht.ActivityIdle},
		SessionID:     "claude-native",
		SessionPath:   transcript,
		ResumeCommand: []string{"claude", "--resume", "claude-native"},
		Location: aht.Location{
			Kind:        aht.MultiplexerTmux,
			ServerID:    "/tmp/tmux.sock",
			SessionID:   "$1",
			SessionName: "workspace",
			PaneID:      "%1",
		},
	}}}
	services := &services{agentStore: source}
	assertTitle := func(summaries []session.AgentSummary, want string) {
		t.Helper()
		assertPickerServiceName(t, summaries, want)

		if got := summaries[0].Agents[0].Task; got != want {
			t.Fatalf("picker task = %q, want %q", got, want)
		}
	}

	snapshot, err := services.LoadAgentSummaries(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	summaries := snapshot.Summaries

	assertTitle(summaries, "Generated title")
	appendPickerNameFixture(
		t,
		transcript,
		`{"type":"custom-title","sessionId":"claude-native","customTitle":"Manual title"}`+"\n",
	)

	published := 0

	err = services.WatchAgentSummaries(
		t.Context(),
		func(_ uint64, snapshot tui.AgentSnapshot, publishErr error) error {
			if publishErr != nil {
				return publishErr
			}

			summaries := snapshot.Summaries

			assertTitle(summaries, "Manual title")

			if published == 0 {
				appendPickerNameFixture(
					t,
					transcript,
					`{"type":"ai-title","sessionId":"claude-native","aiTitle":"Later generated title"}`+"\n",
				)
			}

			published++

			return nil
		},
	)
	if err != nil || published != 2 {
		t.Fatalf("watch result: published=%d err=%v", published, err)
	}

	stored, err := services.agentStore.List(t.Context(), aht.Filter{})
	if err != nil {
		t.Fatal(err)
	}

	if len(stored) != 1 || stored[0].SessionID != "claude-native" {
		t.Fatalf("native resume identity changed: %#v", stored)
	}

	if diff := cmp.Diff(
		[]string{"claude", "--resume", "claude-native"},
		stored[0].ResumeCommand,
	); diff != "" {
		t.Fatalf("native resume command changed (-want +got):\n%s", diff)
	}
}

func TestPickerServicesLoadCodexAndOmpNativeTitles(t *testing.T) {
	root := t.TempDir()

	codexHome := filepath.Join(root, "codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(codexHome, "session_index.jsonl"),
		[]byte(`{"id":"codex-native","thread_name":"Codex project plan"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	ompPath := filepath.Join(root, "omp.jsonl")
	if err := os.WriteFile(
		ompPath,
		[]byte(
			`{"type":"title","title":"OMP design review"}`+"\n"+`{"type":"session","id":"omp-native"}`+"\n",
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	base := aht.Session{
		Incarnation: registry.Incarnation{
			State:      registry.IncarnationLive,
			EvidenceAt: now, TransitionAt: now,
		},
		SchemaVersion: 4,
		Liveness:      aht.Live{Activity: aht.ActivityIdle},
		Location: aht.Location{
			Kind:        aht.MultiplexerTmux,
			ServerID:    "/tmp/tmux.sock",
			SessionID:   "$1",
			SessionName: "workspace",
			PaneID:      "%1",
		},
	}
	codex := base
	codex.ID, codex.Harness, codex.SessionID = "codex-registry", aht.HarnessCodex, "codex-native"
	codex.SessionPath = filepath.Join(codexHome, "sessions", "2026", "rollout.jsonl")
	omp := base
	omp.ID, omp.Harness, omp.SessionID, omp.SessionPath = "omp-registry", aht.HarnessOmp, "omp-native", ompPath
	omp.Location.PaneID = "%2"

	services := &services{agentStore: nameWatchSource{sessions: []aht.Session{codex, omp}}}

	snapshot, err := services.LoadAgentSummaries(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	summaries := snapshot.Summaries

	titles := make(map[string][2]string)

	for _, summary := range summaries {
		for _, agent := range summary.Agents {
			titles[agent.RegistryID] = [2]string{agent.HarnessSession, agent.Task}
		}
	}

	want := map[string][2]string{
		"codex-registry": {"Codex project plan", "Codex project plan"},
		"omp-registry":   {"OMP design review", "OMP design review"},
	}
	if diff := cmp.Diff(want, titles); diff != "" {
		t.Fatalf("native titles and tasks mismatch (-want +got):\n%s", diff)
	}
}

func writePickerAgentRegistry(t *testing.T, path string, agent aht.Session) {
	t.Helper()

	document := map[string]any{
		"schema_version": 4,
		"sessions":       map[string]aht.Session{agent.ID: agent},
	}

	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

type nameWatchSource struct {
	sessions []aht.Session
}

func (s nameWatchSource) List(context.Context, aht.Filter) ([]aht.Session, error) {
	return s.sessions, nil
}

func (s nameWatchSource) Watch(
	ctx context.Context,
	_ aht.Filter,
	publish func(aht.StateSnapshot) error,
) error {
	for revision := range uint64(2) {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("watch fixture canceled: %w", err)
		}

		if err := publish(
			aht.StateSnapshot{Revision: revision + 1, Sessions: s.sessions},
		); err != nil {
			return err
		}
	}

	return nil
}

func assertPickerServiceName(t *testing.T, summaries []session.AgentSummary, want string) {
	t.Helper()

	if len(summaries) != 1 || len(summaries[0].Agents) != 1 ||
		summaries[0].Agents[0].HarnessSession != want {
		t.Fatalf("picker summaries = %#v, want one agent named %q", summaries, want)
	}
}

type captureOriginDispatcher struct {
	gotClient string
	gotVars   gotmux.TmuxVars
}

func (c *captureOriginDispatcher) Accepts(at action.Location, id action.ID) bool {
	return at.Kind == action.LocationOrigin && id == action.SessionSwitch.ID
}

func (c *captureOriginDispatcher) Dispatch(
	ctx context.Context,
	_ action.Invocation,
) (any, error) {
	c.gotClient, c.gotVars, _ = invokingClientFromContext(ctx)

	return struct{}{}, nil
}

func TestServicesInvokingClientPropagationAndNilBridge(t *testing.T) {
	t.Setenv(clientEnvironment, "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	capture := &captureOriginDispatcher{}
	svc := &services{
		clientName: "/dev/pts/42",
		tmuxVars:   gotmux.TmuxVars{TMUX: "/tmp/tmux-1000/default,123,0", TMUXPane: "%7"},
		remote:     RemoteServices{Origin: capture},
	}
	svc.bindOriginActions()

	if svc.TUIServices().OriginBridge != nil {
		t.Fatal("TUIServices().OriginBridge != nil when remote.OriginBridge is nil")
	}

	if !svc.TmuxIsInsideTmux() {
		t.Fatal("TmuxIsInsideTmux() = false when tmuxVars.TMUX is set")
	}

	if _, err := svc.actions.Origin.Dispatch(t.Context(), action.Invocation{}); err != nil {
		t.Fatalf("Origin.Dispatch error = %v", err)
	}

	if capture.gotClient != "/dev/pts/42" ||
		capture.gotVars.TMUX != "/tmp/tmux-1000/default,123,0" ||
		capture.gotVars.TMUXPane != "%7" {
		t.Fatalf(
			"Origin.Dispatch got client=%q vars=%+v, want /dev/pts/42 and popup tmux vars",
			capture.gotClient,
			capture.gotVars,
		)
	}
}
