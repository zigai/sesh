//go:build (linux || darwin) && integration

package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gotmux "github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"
	"golang.org/x/sys/unix"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/setup"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/testsupport/ptytest"
)

func TestNativeTaskPopupCachedToggleAndDeadPaneFallback(t *testing.T) {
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

	panes, err := windows[0].Window().Panes(ctx)
	if err != nil || len(panes) == 0 {
		t.Fatalf("Panes: %v (len=%d)", err, len(panes))
	}

	originPaneID := panes[0].ID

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

	cfg := config.DefaultConfig()
	local := NewLocal(LocalOptions{
		Config:     cfg,
		Server:     server,
		TaskLedger: filepath.Join(t.TempDir(), "tasks.json"),
	})

	caller := action.Caller{
		Client:  string(client.Name),
		Pane:    string(originPaneID),
		Session: string(mainSession.ID()),
		Width:   "120",
		Height:  "40",
	}

	if _, err := local.openTaskPopup(ctx, caller, action.OpenTaskPopup{}); err != nil {
		t.Fatalf("openTaskPopup: %v", err)
	}

	parked := task.NewParkedPopups(server)

	firstModal, err := parked.WindowModalPane(ctx, winID)
	if err != nil || firstModal == "" {
		t.Fatalf(
			"WindowModalPane after initial open = (%q, %v), want non-empty pane",
			firstModal,
			err,
		)
	}

	// Bind C-p using the exact rendered binding from setup.Bindings so we exercise the real
	// run-shell -C "#{E:@sesh_task_popup_command}" expansion path.
	rendered, err := setup.Bindings([]action.Binding{{
		Key:    "C-p",
		Table:  "root",
		Action: action.TaskPopup.ID,
		In:     action.SurfaceTmux,
	}})
	if err != nil {
		t.Fatalf("setup.Bindings: %v", err)
	}

	seq, err := rendered[0].CommandSequence()
	if err != nil {
		t.Fatalf("CommandSequence: %v", err)
	}

	if err := server.Bind(
		ctx,
		gotmux.KeyTable("root"),
		gotmux.Key("C-p"),
		seq,
		gotmux.BindOptions{},
	); err != nil {
		t.Fatalf("Bind C-p: %v", err)
	}

	sendCtrlP := func() {
		t.Helper()

		if _, writeErr := master.Write([]byte{0x10}); writeErr != nil {
			t.Fatalf("write Ctrl+P: %v", writeErr)
		}
	}

	waitModal := func(want gotmux.PaneID) {
		t.Helper()

		limit := time.Now().Add(3 * time.Second)
		for time.Now().Before(limit) {
			got, modalErr := parked.WindowModalPane(ctx, winID)
			if modalErr == nil && got == want {
				return
			}

			time.Sleep(15 * time.Millisecond)
		}

		got, _ := parked.WindowModalPane(ctx, winID)
		t.Fatalf("WindowModalPane = %q, want %q", got, want)
	}

	// Toggle closed via cached fast path.
	sendCtrlP()
	waitModal("")

	// Toggle reopened via cached fast path: must attach the exact same persistent pane.
	sendCtrlP()
	waitModal(firstModal)

	// Toggle closed again.
	sendCtrlP()
	waitModal("")

	// Replace fallback executable in @sesh_task_popup_command with a probe script, kill the
	// parked pane, and confirm Ctrl+P cleanly routes to the fallback instead of failing.
	markerFile := filepath.Join(t.TempDir(), "fallback-invoked")
	probeScript := filepath.Join(t.TempDir(), "fake-sesh")

	if err := os.WriteFile(
		probeScript,
		[]byte("#!/bin/sh\nprintf '%s' \"$*\" > '"+markerFile+"'\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}

	if err := server.Options().SetUser(
		ctx,
		setup.TaskPopupCommandOption,
		local.nativeTaskPopupCommand(probeScript),
	); err != nil {
		t.Fatalf("SetUser fallback command: %v", err)
	}

	killCmd, err := gotmux.NewCommand("kill-pane", "-t", string(firstModal))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := server.Run(ctx, killCmd); err != nil {
		t.Fatalf("kill-pane %s: %v", firstModal, err)
	}

	sendCtrlP()

	fallbackDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(fallbackDeadline) {
		data, readErr := os.ReadFile(markerFile)
		if readErr == nil && strings.Contains(string(data), "task popup") {
			return
		}

		time.Sleep(25 * time.Millisecond)
	}

	t.Fatalf("dead parked pane did not invoke fallback script %s", markerFile)
}
