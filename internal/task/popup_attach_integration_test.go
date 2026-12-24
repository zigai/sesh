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

	parked := task.NewParkedPopups(server)

	paneID, isPlaceholder, err := parked.EnsurePane(
		ctx,
		target,
		gotmux.Size{Width: 100, Height: 30},
	)
	if err != nil {
		t.Fatalf("EnsurePane: %v", err)
	}

	if paneID == "" || isPlaceholder {
		t.Fatalf("EnsurePane = (%q, %v), want live pane", paneID, isPlaceholder)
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

	observedPanes, err := agents.ReadPanes(ctx, server)
	if err != nil {
		t.Fatalf("agents.ObservePanes: %v", err)
	}

	for _, p := range observedPanes {
		if tmuxserver.IsInternalSession(p.SessionName) {
			t.Fatalf("agents.ObservePanes exposed parked pane %+v", p)
		}
	}

	if err := parked.BindOption(
		ctx,
		config.PopupScopeWindow,
		winID,
		mainSession.ID(),
		dir,
		"",
		paneID,
	); err != nil {
		t.Fatalf("BindOption: %v", err)
	}

	if err := parked.Attach(ctx, client.Handle(), paneID, 85, 80); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	modalPane, err := parked.WindowModalPane(ctx, winID)
	if err != nil {
		t.Fatalf("WindowModalPane: %v", err)
	}

	if modalPane != paneID {
		t.Fatalf("WindowModalPane = %q, want %q", modalPane, paneID)
	}

	if err := parked.CloseModal(ctx, client.Handle()); err != nil {
		t.Fatalf("CloseModal: %v", err)
	}

	modalPane, err = parked.WindowModalPane(ctx, winID)
	if err != nil {
		t.Fatalf("WindowModalPane after close: %v", err)
	}

	if modalPane != "" {
		t.Fatalf("WindowModalPane after close = %q, want empty", modalPane)
	}

	samePaneID, isPlaceholder, err := parked.EnsurePane(
		ctx,
		target,
		gotmux.Size{Width: 100, Height: 30},
	)
	if err != nil {
		t.Fatalf("EnsurePane second call: %v", err)
	}

	if samePaneID != paneID || isPlaceholder {
		t.Fatalf(
			"second EnsurePane = (%q, %v), want (%q, false)",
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
	if _, _, err := parked.EnsurePane(
		ctx,
		orphanTarget,
		gotmux.Size{Width: 80, Height: 24},
	); err != nil {
		t.Fatalf("EnsurePane orphan: %v", err)
	}

	taskTarget := task.PopupTarget{
		SessionName: task.PopupSessionName("t-42"),
		Directory:   dir,
		TaskID:      "t-42",
	}
	if _, _, err := parked.EnsurePane(
		ctx,
		taskTarget,
		gotmux.Size{Width: 80, Height: 24},
	); err != nil {
		t.Fatalf("EnsurePane task: %v", err)
	}

	if err := parked.PruneOrphaned(ctx); err != nil {
		t.Fatalf("PruneOrphaned: %v", err)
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

	if err := parked.CloseTaskPopup(ctx, "t-42"); err != nil {
		t.Fatalf("CloseTaskPopup: %v", err)
	}

	parkingWindows = listParkingWindowNames(t, server)
	if strings.Contains(parkingWindows, taskTarget.SessionName) {
		t.Fatalf(
			"task window %q survived CloseTaskPopup; remaining: %q",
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

func TestPopupServerOpenRunWindowReplacesSoleWindow(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	server := tmuxtest.NewServer(t)
	dir := t.TempDir()

	popupSession, err := server.NewSession(ctx, gotmux.NewSessionOptions{
		Name: "pop",
		Dir:  dir,
		Size: gotmux.Size{Width: 80, Height: 24},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	ps := task.NewPopupServer(server)
	rec := task.Record{ID: "t1", Directory: dir}

	if err := ps.OpenRunWindow(ctx, popupSession, rec, "check", []string{"true"}); err != nil {
		t.Fatalf("first OpenRunWindow: %v", err)
	}

	wins, err := popupSession.Windows(ctx)
	if err != nil {
		t.Fatalf("Windows: %v", err)
	}

	for _, w := range wins {
		info, err := w.Window().Info(ctx)
		if err != nil {
			t.Fatalf("Info: %v", err)
		}

		if info.Name != "check" {
			if err := w.Window().Kill(ctx); err != nil {
				t.Fatalf("Kill default window: %v", err)
			}
		}
	}

	if err := ps.OpenRunWindow(ctx, popupSession, rec, "check", []string{"true"}); err != nil {
		t.Fatalf("second OpenRunWindow: %v", err)
	}
}
