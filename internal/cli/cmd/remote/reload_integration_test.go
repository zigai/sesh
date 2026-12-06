//go:build (linux || darwin) && integration

package remote

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	gotmux "github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"

	"github.com/zigai/sesh/internal/app"
	cmdpicker "github.com/zigai/sesh/internal/cli/cmd/picker"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/testsupport/ptytest"
)

func TestPeerLocalWorkspaceRouting(t *testing.T) {
	for _, environment := range [][]string{{"REMOTE_KEY", "VIRTUAL_ENV"}, {}} {
		cfg := config.DefaultConfig()
		cfg.Snapshot.ProcessEnvironment = environment
		cfg.AgentStatus.StorePath = "/custom/aht/remote.json"

		workspace, err := app.Resolve(
			cfg,
			app.Locations{Socket: filepath.Join(t.TempDir(), "absent.sock")},
		)
		if err != nil {
			t.Fatal(err)
		}

		server, err := tmuxserver.Open(workspace.Socket)
		if err != nil {
			t.Fatal(err)
		}

		local, repository := newPeerLocal(workspace, server)
		if local.Server() != server || local.Workflow() == nil {
			t.Fatal("peer local did not retain its workspace server and workflow")
		}

		if err := repository.Close(); err != nil {
			t.Fatal(err)
		}

		keys, err := workspace.ProcessEnvironment()
		if err != nil || !slices.Equal(keys, environment) {
			t.Fatalf("process environment = %#v, %v; want %#v", keys, err, environment)
		}

		if workspace.AgentSource().StorePath() != "/custom/aht/remote.json" {
			t.Fatalf(
				"peer source did not use the configured store path: %q",
				workspace.AgentStore,
			)
		}
	}
}

func TestOriginPickerAdapterResolvesClientFromContextOutsideTmuxEnv(t *testing.T) {
	server := tmuxtest.NewServer(t)
	ctx := t.Context()

	t.Setenv("SESH_TMUX_CLIENT", "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	sess, err := server.NewSession(
		ctx,
		gotmux.NewSessionOptions{Name: "origin-check", Program: gotmux.Exec("sleep", "300")},
	)
	if err != nil {
		t.Fatal(err)
	}

	clientName := attachRemoteTestClient(t, sess)

	cfg := config.DefaultConfig()
	cfg.Remote.EnableReverseBridge = true

	services, err := DefaultPickerRemoteFactory(ctx, cfg, server.Endpoint().SocketPath)
	if err != nil {
		t.Fatal(err)
	}

	if services.OriginBridge == nil {
		t.Fatal("OriginBridge = nil with EnableReverseBridge=true")
	}

	popupCtx := cmdpicker.WithInvokingClient(ctx, clientName, gotmux.TmuxVars{})

	label, rows, err := services.OriginBridge.LoadOriginSessions(popupCtx)
	if err != nil {
		t.Fatalf("LoadOriginSessions(popupCtx) error = %v, want nil for non-bridged client", err)
	}

	if label != "" || rows != nil {
		t.Fatalf(
			"LoadOriginSessions(popupCtx) = (%q, %#v), want empty non-bridged result",
			label,
			rows,
		)
	}

	if _, err := originReturnAction(popupCtx, server.Endpoint().SocketPath); err != nil {
		t.Fatalf("originReturnAction(popupCtx) error = %v, want nil", err)
	}
}

func attachRemoteTestClient(t *testing.T, liveSession gotmux.Session) string {
	t.Helper()

	before, err := liveSession.Clients(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	existing := make(map[gotmux.ClientName]bool, len(before))
	for _, client := range before {
		existing[client.Name] = true
	}

	_, slave := ptytest.Open(t)

	attachCtx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))

	done := make(chan error, 1)
	go func() {
		done <- liveSession.Attach(
			attachCtx,
			gotmux.Streams{In: slave, Out: slave, Err: slave},
			gotmux.AttachOptions{},
		)
	}()

	t.Cleanup(func() {
		cancel()

		select {
		case attachErr := <-done:
			if attachErr != nil {
				t.Logf("attached client stopped: %v", attachErr)
			}
		case <-time.After(5 * time.Second):
			t.Error("attached client did not stop")
		}
	})

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		clients, err := liveSession.Clients(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		for _, client := range clients {
			if !existing[client.Name] && !client.Control {
				return string(client.Name)
			}
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("timed out waiting for attached tmux test client")

	return ""
}
