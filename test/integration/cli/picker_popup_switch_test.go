//go:build linux && integration

package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	gotmux "github.com/zigai/gotmux/tmux"
	"golang.org/x/sys/unix"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/testsupport/ptytest"
)

func TestTmuxPopupSelectionSwitchesOpeningClientAfterClose(t *testing.T) {
	testTmuxPopupSelectionSwitchesOpeningClient(t, false)
}

// tmux targets the most recently active session by default; the switch handoff must still
// validate the opening client against the session that client displays.
func TestTmuxPopupSelectionSwitchesOpeningClientWhenAnotherSessionIsNewest(t *testing.T) {
	testTmuxPopupSelectionSwitchesOpeningClient(t, true)
}

func testTmuxPopupSelectionSwitchesOpeningClient(t *testing.T, newerSession bool) {
	t.Helper()

	fixture := newCLISessionFixture(t)
	artifact := newArtifactBinaryFixture(t)
	origin := fixture.fixtureSession(t)
	target := fixture.newLiveSession(t, "mobile-target")

	master, slave := openPickerPopupPTY(t)
	clientName := attachPickerPopupClient(t, fixture, origin, slave)

	if newerSession {
		fixture.newLiveSession(t, "newest-idle")
	}

	panes, err := origin.Handle().Panes(t.Context())
	if err != nil || len(panes) == 0 {
		t.Fatalf("origin panes: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	command := exec.CommandContext(ctx, artifact.binary,
		"pick", "popup", "--no-config", "--socket", fixture.socket,
		"--client", clientName, "--pane", string(panes[0].ID),
		"--client-session", string(origin.ID), "--history", fixture.historyPath,
		"--repository", fixture.repository, "--lease-root", fixture.leaseRoot,
	)
	command.Dir = artifact.workDir
	command.Env = artifact.env

	var commandOutput bytes.Buffer

	command.Stdout = &commandOutput
	command.Stderr = &commandOutput
	commandDone := runPickerPopupArtifact(command)
	waitForPickerPopupText(t, ctx, master, commandDone, "mobile-target")

	if _, err := master.WriteString("mobile-target\r"); err != nil {
		t.Fatal(err)
	}

	waitForPickerPopupExit(t, ctx, commandDone, commandOutput.String)

	displayed := fixture.clientDisplayedSession(t, clientName)
	for deadline := time.Now().Add(5 * time.Second); displayed != target.ID &&
		time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		displayed = fixture.clientDisplayedSession(t, clientName)
	}

	if displayed != target.ID {
		t.Fatalf("opening client displays %q, want %q", displayed, target.ID)
	}
}

func TestAgentsPopupInitiallySelectsInvokingAgentPane(t *testing.T) {
	fixture := newCLISessionFixture(t)
	artifact := newArtifactBinaryFixture(t)
	origin, secondInfo, registryPath := prepareAgentPickerPopup(t, fixture)
	_, clientSlave := openPickerPopupPTY(t)
	clientName := attachPickerPopupClient(t, fixture, origin, clientSlave)
	master, slave := openPickerPopupPTY(t)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	command := exec.CommandContext(
		ctx,
		artifact.binary,
		"pick",
		"ui",
		"--no-config",
		"--socket",
		fixture.socket,
		"--target-pane",
		string(secondInfo.ID),
		"--current-session-id",
		string(origin.ID),
		"--agent-state",
		registryPath,
		"--popup-child",
		"--history",
		fixture.historyPath,
		"--repository",
		fixture.repository,
		"--lease-root",
		fixture.leaseRoot,
	)
	command.Dir = artifact.workDir
	command.Env = append(slices.Clone(artifact.env), "SESH_TMUX_CLIENT="+clientName)
	command.Stdin = slave
	command.Stdout = slave
	command.Stderr = slave
	commandDone := runPickerPopupArtifact(command)
	waitForPickerPopupText(t, ctx, master, commandDone, "alpha-agent", "zeta-agent")

	if _, err := master.WriteString("\r"); err != nil {
		t.Fatal(err)
	}

	waitForPickerPopupExit(t, ctx, commandDone, func() string { return "" })

	waitForSelectedPickerPane(t, secondInfo)
}

func TestTmuxAgentsPopupShowsLoadingWhileRegistryIsLocked(t *testing.T) {
	fixture := newCLISessionFixture(t)
	artifact := newArtifactBinaryFixture(t)
	origin, secondInfo, registryPath := prepareAgentPickerPopup(t, fixture)
	master, slave := openPickerPopupPTY(t)
	clientName := attachPickerPopupClient(t, fixture, origin, slave)

	lock, err := os.OpenFile(registryPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	})

	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	command := exec.CommandContext(ctx, artifact.binary,
		"pick", "popup", "--no-config", "--socket", fixture.socket,
		"--client", clientName, "--pane", string(secondInfo.ID),
		"--client-session", string(origin.ID), "--agent-state", registryPath,
		"--history", fixture.historyPath, "--repository", fixture.repository,
		"--lease-root", fixture.leaseRoot,
	)
	command.Dir = artifact.workDir
	command.Env = artifact.env

	var commandOutput bytes.Buffer

	command.Stdout = &commandOutput
	command.Stderr = &commandOutput
	commandDone := runPickerPopupArtifact(command)
	waitForPickerPopupText(t, ctx, master, commandDone, "Loading sessions...", "AGENTS")

	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	waitForPickerPopupText(t, ctx, master, commandDone, "alpha-agent", "zeta-agent")

	if _, err := master.WriteString("\r"); err != nil {
		t.Fatal(err)
	}

	waitForPickerPopupExit(t, ctx, commandDone, commandOutput.String)

	waitForSelectedPickerPane(t, secondInfo)
}

func TestTmuxPopupSelectsInvokingAgentWithLinkedWindow(t *testing.T) {
	fixture := newCLISessionFixture(t)
	artifact := newArtifactBinaryFixture(t)
	origin, secondInfo, registryPath := prepareAgentPickerPopup(t, fixture)
	linked := fixture.newLiveSession(t, "linked-session")

	window, err := secondInfo.Handle().Window(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	index := 10
	if _, err := window.Link(
		t.Context(),
		linked.Handle(),
		gotmux.LinkOptions{Index: &index},
	); err != nil {
		t.Fatal(err)
	}

	activeBefore, err := window.ActivePane(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if activeBefore.ID() == secondInfo.ID {
		t.Fatal("fixture already focuses invoking agent pane")
	}

	master, slave := openPickerPopupPTY(t)
	clientName := attachPickerPopupClient(t, fixture, origin, slave)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	command := exec.CommandContext(ctx, artifact.binary,
		"pick", "popup", "--no-config", "--socket", fixture.socket,
		"--client", clientName, "--pane", string(secondInfo.ID),
		"--agent-state", registryPath, "--history", fixture.historyPath,
		"--repository", fixture.repository, "--lease-root", fixture.leaseRoot,
	)
	command.Dir = artifact.workDir
	command.Env = artifact.env

	var commandOutput bytes.Buffer

	command.Stdout = &commandOutput
	command.Stderr = &commandOutput
	commandDone := runPickerPopupArtifact(command)
	waitForPickerPopupText(t, ctx, master, commandDone, "linked-session", "Omp")

	if _, err := master.WriteString("\r"); err != nil {
		t.Fatal(err)
	}

	waitForPickerPopupExit(t, ctx, commandDone, commandOutput.String)

	waitForSelectedPickerPane(t, secondInfo)
}

func prepareAgentPickerPopup(
	t *testing.T,
	fixture *cliSessionFixture,
) (gotmux.SessionInfo, gotmux.PaneInfo, string) {
	t.Helper()
	origin := fixture.fixtureSession(t)

	panes, err := origin.Handle().Panes(t.Context())
	if err != nil || len(panes) == 0 {
		t.Fatalf("origin panes: %v", err)
	}

	first := panes[0].Handle()

	second, err := first.Split(
		t.Context(),
		gotmux.SplitOptions{Direction: gotmux.DirectionVertical},
	)
	if err != nil {
		t.Fatal(err)
	}

	secondInfo, err := second.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if err := first.Select(t.Context()); err != nil {
		t.Fatal(err)
	}

	state := &session.State{Version: session.CurrentHistoryVersion, PopupDisplayMode: "agents"}
	if err := session.NewHistoryStore(fixture.historyPath).Save(t.Context(), state); err != nil {
		t.Fatal(err)
	}

	registryPath := writePickerPopupAgentRegistry(
		t,
		fixture.socket,
		origin,
		[]gotmux.PaneInfo{panes[0], secondInfo},
	)
	if observed, err := agents.LoadLiveAgents(
		t.Context(),
		agents.NewAHTStore(registryPath),
	); err != nil ||
		len(observed) != 2 {
		t.Fatalf("agent registry fixture = %d records, error %v", len(observed), err)
	}

	return origin, secondInfo, registryPath
}

func writePickerPopupAgentRegistry(
	t *testing.T,
	socket string,
	origin gotmux.SessionInfo,
	panes []gotmux.PaneInfo,
) string {
	t.Helper()

	now := time.Now().UTC().Format(time.RFC3339Nano)

	records := make(map[string]any, len(panes))
	for index, pane := range panes {
		id := "alpha-agent"
		if index == 1 {
			id = "zeta-agent"
		}

		records[id] = map[string]any{
			"schema_version": 4,
			"id":             id,
			"harness":        "omp",
			"incarnation": map[string]any{
				"state": "live", "evidence_at": now, "transition_at": now,
			},
			"liveness":            map[string]any{"kind": "live", "activity": "running"},
			"session_id":          id,
			"created_at":          now,
			"updated_at":          now,
			"presence_changed_at": now,
			"activity_changed_at": now,
			"location": map[string]any{
				"kind": "tmux", "server_id": socket, "session_id": string(origin.ID),
				"session_name": origin.Name, "window_id": string(pane.WindowID),
				"pane_id": string(pane.ID), "pane_pid": pane.PID,
			},
		}
	}

	encoded, err := json.Marshal(
		map[string]any{"schema_version": 4, "revision": 1, "sessions": records},
	)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "agents.json")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func openPickerPopupPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()

	master, slave := ptytest.Open(t)
	if err := unix.IoctlSetWinsize(
		int(slave.Fd()),
		unix.TIOCSWINSZ,
		&unix.Winsize{Row: 30, Col: 100},
	); err != nil {
		t.Fatal(err)
	}

	return master, slave
}

func attachPickerPopupClient(
	t *testing.T,
	fixture *cliSessionFixture,
	origin gotmux.SessionInfo,
	slave *os.File,
) string {
	t.Helper()
	attachCtx, cancelAttach := context.WithCancel(context.WithoutCancel(t.Context()))

	attachDone := make(chan error, 1)
	go func() {
		attachDone <- origin.Handle().Attach(
			attachCtx,
			gotmux.Streams{In: slave, Out: slave, Err: slave},
			gotmux.AttachOptions{},
		)
	}()

	t.Cleanup(func() {
		cancelAttach()

		select {
		case err := <-attachDone:
			if err != nil {
				t.Logf("picker popup client stopped: %v", err)
			}
		case <-time.After(5 * time.Second):
		}

		// The popup child keeps writing history for a few milliseconds after the popup closes.
		waitForFixtureIdle(t, fixtureRoot(fixture))
	})

	return fixture.waitForNewCLIClient(t, origin.ID, nil)
}

func runPickerPopupArtifact(command *exec.Cmd) <-chan error {
	done := make(chan error, 1)
	go func() { done <- command.Run() }()

	return done
}

func waitForPickerPopupText(
	t *testing.T,
	ctx context.Context,
	master *os.File,
	commandDone <-chan error,
	needles ...string,
) {
	t.Helper()

	rendered := make(chan struct{})

	var outputMu sync.Mutex

	var captured []byte

	go func() {
		buffer := make([]byte, 4096)
		for {
			n, readErr := master.Read(buffer)
			if n > 0 {
				outputMu.Lock()

				captured = append(captured, buffer[:n]...)

				ready := true
				for _, needle := range needles {
					ready = ready && bytes.Contains(captured, []byte(needle))
				}
				outputMu.Unlock()

				if ready {
					close(rendered)
					return
				}
			}

			if readErr != nil {
				return
			}
		}
	}()

	select {
	case <-rendered:
		return
	case err := <-commandDone:
		outputMu.Lock()
		screen := string(captured)
		outputMu.Unlock()
		t.Fatalf("popup exited before rendering %v: %v: %q", needles, err, screen)
	case <-ctx.Done():
		outputMu.Lock()
		screen := string(captured)
		outputMu.Unlock()
		t.Fatalf("popup did not render %v: %q", needles, screen)
	}
}

func waitForPickerPopupExit(
	t *testing.T,
	ctx context.Context,
	commandDone <-chan error,
	diagnostic func() string,
) {
	t.Helper()

	select {
	case err := <-commandDone:
		if err != nil {
			t.Fatalf("popup failed: %v: %s", err, diagnostic())
		}
	case <-ctx.Done():
		t.Fatal("popup did not finish after selection")
	}
}

func waitForSelectedPickerPane(t *testing.T, want gotmux.PaneInfo) {
	t.Helper()

	var selected gotmux.PaneID

	// The popup is gone before its program focuses the pane, so its launcher can exit first.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		window, err := want.Handle().Window(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		pane, err := window.ActivePane(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		selected = pane.ID()
		if selected == want.ID {
			return
		}
	}

	t.Fatalf("selected pane = %s, want invoking agent %s", selected, want.ID)
}
