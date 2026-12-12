//go:build (linux || darwin) && integration

package task_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	gotmux "github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"
	"golang.org/x/sys/unix"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/testsupport/ptytest"
)

func TestParkedPopupLifecycleAndHiding(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	server := tmuxtest.NewServer(t)

	if !tmuxserver.SupportsPopupAttach(ctx, server) {
		t.Skip("test tmux server does not support display-popup -p")
	}

	dir := t.TempDir()

	mainSession, err := server.NewSession(ctx, gotmux.NewSessionOptions{
		Name: "main",
		Dir:  dir,
		Size: gotmux.Size{Width: 120, Height: 40},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	windows, err := mainSession.Windows(ctx)
	if err != nil || len(windows) == 0 {
		t.Fatalf("Windows: %v (len=%d)", err, len(windows))
	}

	winID := windows[0].Window().ID()

	master, slave := ptytest.Open(t)
	if err := unix.IoctlSetWinsize(
		int(slave.Fd()),
		unix.TIOCSWINSZ,
		&unix.Winsize{Row: 40, Col: 120},
	); err != nil {
		t.Fatal(err)
	}

	go func() { _, _ = io.Copy(io.Discard, master) }()

	attachCtx, cancelAttach := context.WithCancel(context.WithoutCancel(ctx))
	attachDone := make(chan error, 1)

	go func() {
		attachDone <- mainSession.Attach(
			attachCtx,
			gotmux.Streams{In: slave, Out: slave, Err: slave},
			gotmux.AttachOptions{},
		)
	}()

	t.Cleanup(func() {
		cancelAttach()

		select {
		case attachErr := <-attachDone:
			if attachErr != nil {
				t.Logf("attach stopped: %v", attachErr)
			}
		case <-time.After(3 * time.Second):
		}
	})

	var client gotmux.ClientInfo

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		clients, listErr := server.Clients(ctx)
		if listErr == nil && len(clients) > 0 {
			client = clients[0]
			break
		}

		time.Sleep(25 * time.Millisecond)
	}

	if client.Name == "" {
		t.Fatal("timed out waiting for attached tmux client")
	}

	target := task.PopupTarget{
		SessionName: task.ParkedPopupWindowName(
			config.PopupScopeWindow,
			string(winID),
			string(mainSession.ID()),
			dir,
			"",
		),
		Directory: dir,
	}

	paneID, isPlaceholder, err := task.EnsureParkedPopupPane(
		ctx,
		server,
		target,
		gotmux.Size{Width: 100, Height: 30},
	)
	if err != nil {
		t.Fatalf("EnsureParkedPopupPane: %v", err)
	}

	if paneID == "" || isPlaceholder {
		t.Fatalf("EnsureParkedPopupPane = (%q, %v), want live pane", paneID, isPlaceholder)
	}

	liveSessions, err := session.ListLive(ctx, server, "")
	if err != nil {
		t.Fatalf("session.ListLive: %v", err)
	}

	for _, s := range liveSessions {
		if tmuxserver.IsInternalSession(s.Name) {
			t.Fatalf("session.ListLive exposed internal parking session %q", s.Name)
		}
	}

	observedPanes, err := agents.ObservePanes(ctx, server)
	if err != nil {
		t.Fatalf("agents.ObservePanes: %v", err)
	}

	for _, p := range observedPanes {
		if tmuxserver.IsInternalSession(p.SessionName) {
			t.Fatalf("agents.ObservePanes exposed parked pane %+v", p)
		}
	}

	if err := task.BindPopupOption(
		ctx,
		server,
		config.PopupScopeWindow,
		winID,
		mainSession.ID(),
		dir,
		"",
		paneID,
	); err != nil {
		t.Fatalf("BindPopupOption: %v", err)
	}

	if err := task.AttachParkedPopup(ctx, server, client.Handle(), paneID, 85, 80); err != nil {
		t.Fatalf("AttachParkedPopup: %v", err)
	}

	modalPane, err := task.WindowModalPane(ctx, server, winID)
	if err != nil {
		t.Fatalf("WindowModalPane: %v", err)
	}

	if modalPane != paneID {
		t.Fatalf("WindowModalPane = %q, want %q", modalPane, paneID)
	}

	if err := task.CloseModalPopup(ctx, server, client.Handle()); err != nil {
		t.Fatalf("CloseModalPopup: %v", err)
	}

	modalPane, err = task.WindowModalPane(ctx, server, winID)
	if err != nil {
		t.Fatalf("WindowModalPane after close: %v", err)
	}

	if modalPane != "" {
		t.Fatalf("WindowModalPane after close = %q, want empty", modalPane)
	}

	samePaneID, isPlaceholder, err := task.EnsureParkedPopupPane(
		ctx,
		server,
		target,
		gotmux.Size{Width: 100, Height: 30},
	)
	if err != nil {
		t.Fatalf("EnsureParkedPopupPane second call: %v", err)
	}

	if samePaneID != paneID || isPlaceholder {
		t.Fatalf(
			"second EnsureParkedPopupPane = (%q, %v), want (%q, false)",
			samePaneID,
			isPlaceholder,
			paneID,
		)
	}

	orphanTarget := task.PopupTarget{
		SessionName: task.ParkedPopupWindowName(
			config.PopupScopeWindow,
			"@99999",
			string(mainSession.ID()),
			dir,
			"",
		),
		Directory: dir,
	}
	if _, _, err := task.EnsureParkedPopupPane(
		ctx,
		server,
		orphanTarget,
		gotmux.Size{Width: 80, Height: 24},
	); err != nil {
		t.Fatalf("EnsureParkedPopupPane orphan: %v", err)
	}

	taskTarget := task.PopupTarget{
		SessionName: task.PopupSessionName("t-42"),
		Directory:   dir,
		TaskID:      "t-42",
	}
	if _, _, err := task.EnsureParkedPopupPane(
		ctx,
		server,
		taskTarget,
		gotmux.Size{Width: 80, Height: 24},
	); err != nil {
		t.Fatalf("EnsureParkedPopupPane task: %v", err)
	}

	if err := task.PruneOrphanedParkedPopups(ctx, server); err != nil {
		t.Fatalf("PruneOrphanedParkedPopups: %v", err)
	}

	parkingWindows := listParkingWindowNames(t, server)
	if strings.Contains(parkingWindows, orphanTarget.SessionName) {
		t.Fatalf(
			"orphan window %q was not pruned; remaining: %q",
			orphanTarget.SessionName,
			parkingWindows,
		)
	}

	if !strings.Contains(parkingWindows, target.SessionName) {
		t.Fatalf("live window %q was pruned; remaining: %q", target.SessionName, parkingWindows)
	}

	if !strings.Contains(parkingWindows, taskTarget.SessionName) {
		t.Fatalf("task window %q was pruned; remaining: %q", taskTarget.SessionName, parkingWindows)
	}

	if err := task.CloseParkedTaskPopup(ctx, server, "t-42"); err != nil {
		t.Fatalf("CloseParkedTaskPopup: %v", err)
	}

	parkingWindows = listParkingWindowNames(t, server)
	if strings.Contains(parkingWindows, taskTarget.SessionName) {
		t.Fatalf(
			"task window %q survived CloseParkedTaskPopup; remaining: %q",
			taskTarget.SessionName,
			parkingWindows,
		)
	}
}

func listParkingWindowNames(t *testing.T, server *gotmux.Server) string {
	t.Helper()

	res, err := server.Read(t.Context(), gotmux.ReadRequest{
		Windows: gotmux.PresentValue(gotmux.QueryOptions{
			Filter: gotmux.Format(
				"#{==:#{session_name}," + tmuxserver.PopupParkingSessionName + "}",
			),
		}),
	})
	if err != nil {
		t.Fatalf("Read parking windows: %v", err)
	}

	names := make([]string, 0, len(res.Windows))
	for _, w := range res.Windows {
		names = append(names, w.Name)
	}

	return strings.Join(names, ",")
}
