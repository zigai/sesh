//go:build linux && integration

package picker

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gotmux "github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/pickeripc"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/task"
	"github.com/zigai/sesh/internal/testsupport/ptytest"
)

func TestPickerDaemonServesPopupAndRejectsMismatchedBuild(t *testing.T) {
	server := tmuxtest.NewServer(t)
	ctx := t.Context()

	origin := originSession(t, server)
	if _, err := server.NewSession(
		ctx,
		gotmux.NewSessionOptions{Name: "daemon-target", Program: gotmux.Exec("sleep", "300")},
	); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	ipcSock := filepath.Join(root, "picker.sock")
	workspace := resolvePickerTestWorkspace(t, config.DefaultConfig(), app.Locations{
		Socket:          server.Endpoint().SocketPath,
		Repository:      filepath.Join(root, "repository"),
		LeaseRoot:       filepath.Join(root, "leases"),
		History:         historyPath(t, root),
		FinalSaveStatus: "",
		AgentStore:      filepath.Join(root, "agents.json"),
	})

	daemonCtx, cancelDaemon := context.WithCancel(ctx)
	defer cancelDaemon()

	d, err := openPickerDaemon(
		daemonCtx,
		nil,
		workspace,
		ipcSock,
		"",
		true,
		"v-test-build",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- d.serve(daemonCtx)
	}()

	t.Cleanup(func() {
		cancelDaemon()

		if serveErr := <-serveDone; serveErr != nil {
			t.Errorf("daemon serve: %v", serveErr)
		}

		_ = d.close()
	})

	waitForIPCSocket(t, ipcSock)

	// 1. Version mismatch must return FrameFallback cleanly before touching TTY.
	t.Run("fallback on build mismatch", func(t *testing.T) {
		master, slave := ptytest.Open(t)
		_ = master

		conn := dialIPC(t, ipcSock)
		defer func() { _ = conn.Close() }()

		hello := pickeripc.Hello{
			BuildID: "v-other-build",
			Width:   100,
			Height:  30,
			Args:    []string{"pick", "ui", "--socket", workspace.Socket, "--no-config"},
			Env:     []string{"TERM=xterm-256color"},
		}
		if err := pickeripc.WriteHello(conn, hello, int(slave.Fd()), int(slave.Fd())); err != nil {
			t.Fatal(err)
		}

		kind, _, err := pickeripc.ReadFrame(conn)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}

		if kind != pickeripc.FrameFallback {
			t.Fatalf("frame kind = %d, want FrameFallback (%d)", kind, pickeripc.FrameFallback)
		}
	})

	// 2. Valid handshake renders daemon-target quickly and closes on Esc.
	t.Run("serves popup and closes on Esc", func(t *testing.T) {
		master, slave := ptytest.Open(t)

		conn := dialIPC(t, ipcSock)
		defer func() { _ = conn.Close() }()

		hello := pickeripc.Hello{
			BuildID: "v-test-build",
			Width:   100,
			Height:  30,
			Args: []string{
				"pick", "ui",
				"--socket", workspace.Socket,
				"--no-config",
				"--mode", "sesh",
				"--current-session-id", string(origin.ID),
			},
			Env: []string{"TERM=xterm-256color", "COLORTERM=truecolor"},
		}

		started := time.Now()

		if err := pickeripc.WriteHello(conn, hello, int(slave.Fd()), int(slave.Fd())); err != nil {
			t.Fatal(err)
		}

		kind, _, err := pickeripc.ReadFrame(conn)
		if err != nil || kind != pickeripc.FrameReady {
			t.Fatalf("handshake reply = %d, %v; want FrameReady", kind, err)
		}

		var out bytes.Buffer

		buf := make([]byte, 4096)
		deadline := time.Now().Add(3 * time.Second)
		found := false

		for time.Now().Before(deadline) {
			_ = master.SetReadDeadline(time.Now().Add(20 * time.Millisecond))

			n, _ := master.Read(buf)
			if n > 0 {
				out.Write(buf[:n])

				if bytes.Contains(out.Bytes(), []byte("daemon-target")) {
					found = true

					break
				}
			}
		}

		renderElapsed := time.Since(started)

		if !found {
			t.Fatalf("daemon popup did not render daemon-target; got %q", out.String())
		}

		escStart := time.Now()

		if _, err := master.Write([]byte{escByte}); err != nil {
			t.Fatal(err)
		}

		kind, payload, err := pickeripc.ReadFrame(conn)
		if err != nil || kind != pickeripc.FrameExit {
			t.Fatalf("exit reply = %d, %v; want FrameExit", kind, err)
		}

		code, err := pickeripc.DecodeExit(payload)
		if err != nil || code != 0 {
			t.Fatalf("exit code = %d, %v; want 0", code, err)
		}

		t.Logf("daemon popup render=%v esc_close=%v", renderElapsed, time.Since(escStart))
	})

	t.Run("C shim serves daemon popup and falls back when unavailable", func(t *testing.T) {
		shimPath := compilePopupShimForTest(t, "v-test-build")
		wrongShimPath := compilePopupShimForTest(t, "v-other-build")

		fallbackScript := filepath.Join(t.TempDir(), "fake-sesh.sh")
		if err := os.WriteFile(
			fallbackScript,
			[]byte("#!/bin/sh\nprintf 'FALLBACK:%s\\n' \"$*\"\n"),
			0o700,
		); err != nil {
			t.Fatal(err)
		}

		// 1. Live daemon path through C shim over PTY.
		master, slave := ptytest.Open(t)
		cmd := exec.CommandContext(
			t.Context(),
			shimPath,
			"--ipc-socket", ipcSock,
			"--fallback", fallbackScript,
			"--",
			"pick", "ui",
			"--socket", workspace.Socket,
			"--no-config",
			"--mode", "sesh",
			"--current-session-id", string(origin.ID),
		)
		cmd.Stdin = slave
		cmd.Stdout = slave
		cmd.Stderr = slave

		cmd.Env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")

		started := time.Now()

		if err := cmd.Start(); err != nil {
			t.Fatalf("start C shim: %v", err)
		}

		_ = slave.Close()

		var out bytes.Buffer

		buf := make([]byte, 4096)
		deadline := time.Now().Add(3 * time.Second)
		found := false

		for time.Now().Before(deadline) {
			_ = master.SetReadDeadline(time.Now().Add(20 * time.Millisecond))

			n, _ := master.Read(buf)
			if n > 0 {
				out.Write(buf[:n])

				if bytes.Contains(out.Bytes(), []byte("daemon-target")) {
					found = true

					break
				}
			}
		}

		renderElapsed := time.Since(started)

		if !found {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()

			t.Fatalf("C shim daemon popup did not render daemon-target; got %q", out.String())
		}

		escStart := time.Now()

		if _, err := master.Write([]byte{escByte}); err != nil {
			t.Fatal(err)
		}

		if err := cmd.Wait(); err != nil {
			t.Fatalf("C shim exited with error: %v", err)
		}

		t.Logf("C shim -> daemon render=%v esc_close=%v", renderElapsed, time.Since(escStart))

		// 2. Fallback when socket does not exist.
		missingOut, err := exec.CommandContext(
			t.Context(),
			shimPath,
			"--ipc-socket", filepath.Join(t.TempDir(), "missing.sock"),
			"--fallback", fallbackScript,
			"--",
			"pick", "ui", "--mode", "agents",
		).CombinedOutput()
		if err != nil || !strings.Contains(string(missingOut), "FALLBACK:pick ui --mode agents") {
			t.Fatalf("missing socket fallback = %q, err=%v", string(missingOut), err)
		}

		// 3. Fallback when daemon rejects mismatched build ID.
		master2, slave2 := ptytest.Open(t)
		cmd2 := exec.CommandContext(
			t.Context(),
			wrongShimPath,
			"--ipc-socket", ipcSock,
			"--fallback", fallbackScript,
			"--",
			"pick", "ui", "--mode", "sesh",
		)
		cmd2.Stdin = slave2
		cmd2.Stdout = slave2
		cmd2.Stderr = slave2

		if err := cmd2.Start(); err != nil {
			t.Fatalf("start mismatched C shim: %v", err)
		}

		_ = slave2.Close()

		var fbOut bytes.Buffer

		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			_ = master2.SetReadDeadline(time.Now().Add(20 * time.Millisecond))

			n, _ := master2.Read(buf)
			if n > 0 {
				fbOut.Write(buf[:n])

				if bytes.Contains(fbOut.Bytes(), []byte("FALLBACK:pick ui --mode sesh")) {
					break
				}
			}
		}

		if err := cmd2.Wait(); err != nil {
			t.Fatalf("mismatched C shim wait: %v", err)
		}

		if !strings.Contains(fbOut.String(), "FALLBACK:pick ui --mode sesh") {
			t.Fatalf("build mismatch fallback output = %q", fbOut.String())
		}
	})

	t.Run("serves task popup-exec via FrameExec and prunes orphans", func(t *testing.T) {
		popupSocket := "sesh-popup-test-" + filepath.Base(t.TempDir())

		cfg := config.DefaultConfig()
		cfg.Tasks.PopupSocket = popupSocket
		cfg.Tasks.PopupScope = config.PopupScopeWindow

		taskWorkspace := resolvePickerTestWorkspace(t, cfg, app.Locations{
			Socket:          server.Endpoint().SocketPath,
			Repository:      filepath.Join(root, "task-repository"),
			LeaseRoot:       filepath.Join(root, "task-leases"),
			History:         historyPath(t, t.TempDir()),
			FinalSaveStatus: "",
			AgentStore:      filepath.Join(root, "task-agents.json"),
		})

		taskSock := filepath.Join(root, "task-picker.sock")

		taskCtx, cancelTask := context.WithCancel(ctx)
		defer cancelTask()

		td, err := openPickerDaemon(
			taskCtx,
			nil,
			taskWorkspace,
			taskSock,
			"",
			true,
			"v-test-build",
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}

		taskDone := make(chan error, 1)
		go func() {
			taskDone <- td.serve(taskCtx)
		}()

		t.Cleanup(func() {
			cancelTask()

			if serveErr := <-taskDone; serveErr != nil {
				t.Errorf("task daemon serve: %v", serveErr)
			}

			_ = td.close()

			if popupSrv, popErr := tmuxserver.OpenNamed(
				server.Endpoint().SocketPath,
				popupSocket,
				"/dev/null",
			); popErr == nil {
				_ = popupSrv.Kill(context.WithoutCancel(ctx))
			}
		})

		waitForIPCSocket(t, taskSock)

		windows, err := server.Windows(ctx)
		if err != nil {
			t.Fatalf("list outer windows: %v", err)
		}

		if len(windows) < 2 {
			t.Fatalf("outer windows = %d; want at least 2", len(windows))
		}

		liveWin1 := string(windows[0].ID)
		liveWin2 := string(windows[1].ID)

		// 1. Cold start: when no popup tmux server is running yet, the daemon
		// returns FrameFallback without spawning the popup server inside its
		// own process/service cgroup.
		master, slave := ptytest.Open(t)
		_ = master

		workDir := t.TempDir()

		sendPopupHello := func(windowID string) (byte, []byte) {
			t.Helper()

			conn := dialIPC(t, taskSock)
			defer func() { _ = conn.Close() }()

			hello := pickeripc.Hello{
				BuildID: "v-test-build",
				Width:   110,
				Height:  32,
				Args: []string{
					"task",
					"popup-exec",
					"--socket",
					taskWorkspace.Socket,
					"--no-config",
				},
				Env: []string{
					"SESH_OUTER_SOCKET=" + taskWorkspace.Socket,
					"SESH_OUTER_CLIENT=/dev/pts/1",
					"SESH_OUTER_SESSION=" + string(origin.ID),
					"SESH_OUTER_WINDOW=" + windowID,
					"SESH_OUTER_DIR=" + workDir,
					"SESH_OUTER_TERM=tmux-256color",
					"SESH_POPUP_TTY=/dev/pts/99",
				},
			}
			if err := pickeripc.WriteHello(
				conn,
				hello,
				int(slave.Fd()),
				int(slave.Fd()),
			); err != nil {
				t.Fatal(err)
			}

			kind, payload, err := pickeripc.ReadFrame(conn)
			if err != nil {
				t.Fatalf("ReadFrame(%s): %v", windowID, err)
			}

			return kind, payload
		}

		coldKind, _ := sendPopupHello(liveWin1)
		if coldKind != pickeripc.FrameFallback {
			t.Fatalf(
				"cold-start reply = %d; want FrameFallback (%d)",
				coldKind,
				pickeripc.FrameFallback,
			)
		}

		popupSrv, err := tmuxserver.OpenNamed(
			server.Endpoint().SocketPath,
			popupSocket,
			"/dev/null",
		)
		if err != nil {
			t.Fatalf("open popup server: %v", err)
		}

		if _, err := popupSrv.Sessions(ctx); !errors.Is(err, gotmux.ErrNoServer) {
			t.Fatalf("popup server sessions after cold-start IPC = %v; want ErrNoServer", err)
		}

		// 2. Fallback path (outside the picker daemon) starts the popup server.
		fallbackLocal := app.NewLocal(app.LocalOptions{
			Config:      cfg,
			Server:      server,
			HistoryPath: taskWorkspace.History,
			TaskLedger:  taskWorkspace.Tasks,
			WorkState:   taskWorkspace.Work,
			WorktreeDir: taskWorkspace.WorktreeDir,
		})
		if _, err := fallbackLocal.PrepareTaskPopupExec(ctx, app.TaskPopupExecRequest{
			OuterSocket:  taskWorkspace.Socket,
			OuterClient:  "/dev/pts/1",
			OuterSession: string(origin.ID),
			OuterWindow:  liveWin1,
			OuterDir:     workDir,
			OuterTerm:    "tmux-256color",
			PopupTTY:     "/dev/pts/99",
			Width:        110,
			Height:       32,
		}); err != nil {
			t.Fatalf("fallback PrepareTaskPopupExec: %v", err)
		}

		// 3. Warm IPC handshakes return FrameExec for both the existing window
		// session (liveWin1) and a brand-new window session (liveWin2) on the running server.
		wantSession1 := task.WindowPopupSessionName(taskWorkspace.Socket, liveWin1)
		wantSession2 := task.WindowPopupSessionName(taskWorkspace.Socket, liveWin2)

		for _, tc := range []struct {
			windowID string
			session  string
		}{
			{windowID: liveWin1, session: wantSession1},
			{windowID: liveWin2, session: wantSession2},
		} {
			kind, payload := sendPopupHello(tc.windowID)
			if kind != pickeripc.FrameExec {
				t.Fatalf(
					"warm reply(%s) = %d; want FrameExec (%d)",
					tc.windowID,
					kind,
					pickeripc.FrameExec,
				)
			}

			plan, err := pickeripc.DecodeExec(payload)
			if err != nil {
				t.Fatalf("DecodeExec(%s): %v", tc.windowID, err)
			}

			joined := strings.Join(plan.Argv, " ")
			for _, want := range []string{"-L " + popupSocket, "attach-session -d -t =" + tc.session} {
				if !strings.Contains(joined, want) {
					t.Fatalf("exec argv(%s) = %q, missing %q", tc.windowID, joined, want)
				}
			}
		}

		// 4. C shim receives FrameExec, execs tmux attach-session, and detaches on C-p.
		shimPath := compilePopupShimForTest(t, "v-test-build")
		shimMaster, shimSlave := ptytest.Open(t)
		shimCmd := exec.CommandContext(
			t.Context(),
			shimPath,
			"--ipc-socket", taskSock,
			"--fallback", "/bin/false",
			"--",
			"task", "popup-exec",
			"--socket", taskWorkspace.Socket,
			"--no-config",
		)
		shimCmd.Stdin = shimSlave
		shimCmd.Stdout = shimSlave
		shimCmd.Stderr = shimSlave

		shimCmd.Env = append(
			os.Environ(),
			"TERM=xterm-256color",
			"TMUX="+taskWorkspace.Socket+",1,0",
			"SESH_OUTER_SOCKET="+taskWorkspace.Socket,
			"SESH_OUTER_CLIENT=/dev/pts/1",
			"SESH_OUTER_SESSION="+string(origin.ID),
			"SESH_OUTER_WINDOW="+liveWin1,
			"SESH_OUTER_DIR="+workDir,
			"SESH_OUTER_TERM=xterm-256color",
		)

		if err := shimCmd.Start(); err != nil {
			t.Fatalf("start C shim for task popup: %v", err)
		}

		_ = shimSlave.Close()

		attached := false

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			clients, _ := popupSrv.Clients(ctx)
			if len(clients) > 0 {
				attached = true

				break
			}

			time.Sleep(15 * time.Millisecond)
		}

		if !attached {
			_ = shimCmd.Process.Kill()
			_ = shimCmd.Wait()

			t.Fatal("C shim did not attach to popup tmux session via FrameExec")
		}

		// C-p (0x10) triggers detach-client inside popup tmux.
		if _, err := shimMaster.Write([]byte{0x10}); err != nil {
			t.Fatal(err)
		}

		if err := shimCmd.Wait(); err != nil {
			t.Fatalf("C shim task popup exited with error: %v", err)
		}

		// 5. Orphan pruning removes dead @999 session while preserving live window and task-* sessions.
		orphanSession := task.WindowPopupSessionName(taskWorkspace.Socket, "@999")
		if _, err := popupSrv.NewSession(
			ctx,
			gotmux.NewSessionOptions{Name: orphanSession, Program: gotmux.Exec("sleep", "60")},
		); err != nil {
			t.Fatal(err)
		}

		if _, err := popupSrv.NewSession(
			ctx,
			gotmux.NewSessionOptions{Name: "task-keep", Program: gotmux.Exec("sleep", "60")},
		); err != nil {
			t.Fatal(err)
		}

		if err := task.NewPopupServer(popupSrv).PruneOrphaned(ctx, server); err != nil {
			t.Fatalf("PruneOrphaned: %v", err)
		}

		sessions, err := popupSrv.Sessions(ctx)
		if err != nil {
			t.Fatal(err)
		}

		haveOrphan := false
		haveLive1 := false
		haveLive2 := false
		haveTask := false

		for _, s := range sessions {
			switch s.Name {
			case orphanSession:
				haveOrphan = true
			case wantSession1:
				haveLive1 = true
			case wantSession2:
				haveLive2 = true
			case "task-keep":
				haveTask = true
			}
		}

		if haveOrphan {
			t.Fatalf("orphan popup session %q was not pruned", orphanSession)
		}

		if !haveLive1 || !haveLive2 {
			t.Fatalf("live window popup sessions pruned (live1=%v, live2=%v)", haveLive1, haveLive2)
		}

		if !haveTask {
			t.Fatal("task-keep popup session was erroneously pruned")
		}
	})
}

func compilePopupShimForTest(t *testing.T, buildID string) string {
	t.Helper()

	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler available")
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}

	src := filepath.Join(wd, "..", "..", "..", "..", "cmd", "sesh-popup", "main.c")
	outPath := filepath.Join(t.TempDir(), "sesh-popup")

	compile := exec.CommandContext(
		t.Context(),
		cc,
		"-O2", "-Wall", "-Wextra", "-Werror", "-std=c11",
		"-DSESH_BUILD_ID=\""+buildID+"\"",
		"-o", outPath,
		src,
	)
	if output, err := compile.CombinedOutput(); err != nil {
		t.Fatalf("compile sesh-popup failed: %v\n%s", err, string(output))
	}

	return outPath
}

func waitForIPCSocket(t *testing.T, path string) {
	t.Helper()

	var dialer net.Dialer

	dialer.Timeout = 50 * time.Millisecond

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := dialer.DialContext(t.Context(), "unix", path)
		if err == nil {
			_ = conn.Close()

			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("picker daemon socket %q did not become ready", path)
}

func dialIPC(t *testing.T, path string) *net.UnixConn {
	t.Helper()

	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatalf("dial %q: %v", path, err)
	}

	return conn
}

type daemonOriginProbe struct {
	server *gotmux.Server
	loaded chan daemonOriginResult
}

type daemonOriginResult struct {
	client string
	err    error
}

func (p *daemonOriginProbe) LoadSessions(ctx context.Context) ([]session.Session, error) {
	client, err := InvokingPickerClient(ctx, p.server)
	select {
	case p.loaded <- daemonOriginResult{client: string(client.Name), err: err}:
	default:
	}

	return nil, err
}

func (p *daemonOriginProbe) Accepts(at action.Location, id action.ID) bool {
	return at.Kind == action.LocationOrigin && id == action.SessionSwitch.ID
}

func (p *daemonOriginProbe) Dispatch(ctx context.Context, _ action.Invocation) (any, error) {
	return InvokingPickerClient(ctx, p.server)
}

func TestPickerDaemonPropagatesInvokingClientToOriginBridge(t *testing.T) {
	server := tmuxtest.NewServer(t)
	ctx := t.Context()

	t.Setenv(clientEnvironment, "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	origin := originSession(t, server)
	clientName := attachPickerTestClient(t, origin.Handle())

	root := t.TempDir()
	ipcSock := filepath.Join(root, "picker.sock")
	workspace := resolvePickerTestWorkspace(t, config.DefaultConfig(), app.Locations{
		Socket:          server.Endpoint().SocketPath,
		Repository:      filepath.Join(root, "repository"),
		LeaseRoot:       filepath.Join(root, "leases"),
		History:         historyPath(t, root),
		FinalSaveStatus: "",
		AgentStore:      filepath.Join(root, "agents.json"),
	})

	probe := &daemonOriginProbe{
		server: server,
		loaded: make(chan daemonOriginResult, 1),
	}
	remoteFactory := func(context.Context, *config.Config, string) (RemoteServices, error) {
		return RemoteServices{Remote: nil, Peer: nil, OriginBridge: probe, Origin: probe}, nil
	}

	daemonCtx, cancelDaemon := context.WithCancel(ctx)
	defer cancelDaemon()

	d, err := openPickerDaemon(
		daemonCtx,
		nil,
		workspace,
		ipcSock,
		"",
		true,
		"v-origin-test",
		remoteFactory,
	)
	if err != nil {
		t.Fatal(err)
	}

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- d.serve(daemonCtx)
	}()

	t.Cleanup(func() {
		cancelDaemon()

		if serveErr := <-serveDone; serveErr != nil {
			t.Errorf("daemon serve: %v", serveErr)
		}

		_ = d.close()
	})

	waitForIPCSocket(t, ipcSock)

	master, slave := ptytest.Open(t)

	conn := dialIPC(t, ipcSock)
	defer func() { _ = conn.Close() }()

	hello := pickeripc.Hello{
		BuildID: "v-origin-test",
		Width:   100,
		Height:  30,
		Args: []string{
			"pick", "ui",
			"--socket", workspace.Socket,
			"--no-config",
			"--mode", "sesh",
			"--popup-child",
			"--current-session-id", string(origin.ID),
		},
		Env: []string{
			"TERM=xterm-256color",
			clientEnvironment + "=" + clientName,
		},
	}
	if err := pickeripc.WriteHello(conn, hello, int(slave.Fd()), int(slave.Fd())); err != nil {
		t.Fatal(err)
	}

	kind, _, err := pickeripc.ReadFrame(conn)
	if err != nil || kind != pickeripc.FrameReady {
		t.Fatalf("handshake reply = %d, %v; want FrameReady", kind, err)
	}

	var result daemonOriginResult
	select {
	case result = <-probe.loaded:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OriginBridge.LoadSessions")
	}

	if _, err := master.Write([]byte{escByte}); err != nil {
		t.Fatal(err)
	}

	if kind, _, err = pickeripc.ReadFrame(conn); err != nil || kind != pickeripc.FrameExit {
		t.Fatalf("exit reply = %d, %v; want FrameExit", kind, err)
	}

	if result.err != nil {
		t.Fatalf("OriginBridge.LoadSessions failed: %v", result.err)
	}

	if result.client != clientName {
		t.Fatalf("resolved invoking client = %q, want %q", result.client, clientName)
	}
}

func TestPickerDaemonDrainsActivePopupAcrossShutdown(t *testing.T) {
	server := tmuxtest.NewServer(t)
	ctx := t.Context()

	origin := originSession(t, server)
	if _, err := server.NewSession(
		ctx,
		gotmux.NewSessionOptions{Name: "drain-target", Program: gotmux.Exec("sleep", "300")},
	); err != nil {
		t.Fatal(err)
	}

	openPopup := func(
		t *testing.T,
		grace time.Duration,
	) (string, *os.File, *net.UnixConn, context.CancelFunc, <-chan struct{}, *error) {
		t.Helper()

		root := t.TempDir()
		ipcSock := filepath.Join(root, "picker.sock")
		workspace := resolvePickerTestWorkspace(t, config.DefaultConfig(), app.Locations{
			Socket:          server.Endpoint().SocketPath,
			Repository:      filepath.Join(root, "repository"),
			LeaseRoot:       filepath.Join(root, "leases"),
			History:         historyPath(t, root),
			FinalSaveStatus: "",
			AgentStore:      filepath.Join(root, "agents.json"),
		})

		daemonCtx, cancelDaemon := context.WithCancel(ctx)

		d, err := openPickerDaemon(
			daemonCtx,
			nil,
			workspace,
			ipcSock,
			"",
			true,
			"v-drain-test",
			nil,
		)
		if err != nil {
			cancelDaemon()
			t.Fatal(err)
		}

		d.shutdownGrace = grace

		served := make(chan struct{})

		var serveErr error

		go func() {
			defer close(served)

			serveErr = d.serve(daemonCtx)
		}()

		t.Cleanup(func() {
			cancelDaemon()
			<-served

			_ = d.close()
		})

		waitForIPCSocket(t, ipcSock)

		master, slave := ptytest.Open(t)
		conn := dialIPC(t, ipcSock)
		t.Cleanup(func() { _ = conn.Close() })

		hello := pickeripc.Hello{
			BuildID: "v-drain-test",
			Width:   100,
			Height:  30,
			Args: []string{
				"pick", "ui",
				"--socket", workspace.Socket,
				"--no-config",
				"--mode", "sesh",
				"--current-session-id", string(origin.ID),
			},
			Env: []string{"TERM=xterm-256color", "COLORTERM=truecolor"},
		}
		if err := pickeripc.WriteHello(conn, hello, int(slave.Fd()), int(slave.Fd())); err != nil {
			t.Fatal(err)
		}

		kind, _, err := pickeripc.ReadFrame(conn)
		if err != nil || kind != pickeripc.FrameReady {
			t.Fatalf("handshake reply = %d, %v; want FrameReady", kind, err)
		}

		var out bytes.Buffer

		buf := make([]byte, 4096)
		deadline := time.Now().Add(3 * time.Second)
		found := false

		for time.Now().Before(deadline) {
			_ = master.SetReadDeadline(time.Now().Add(20 * time.Millisecond))

			n, _ := master.Read(buf)
			if n > 0 {
				out.Write(buf[:n])

				if bytes.Contains(out.Bytes(), []byte("drain-target")) {
					found = true

					break
				}
			}
		}

		if !found {
			t.Fatalf("daemon popup did not render drain-target; got %q", out.String())
		}

		return ipcSock, master, conn, cancelDaemon, served, &serveErr
	}

	t.Run("keeps open popup alive until user closes it", func(t *testing.T) {
		ipcSock, master, conn, cancelDaemon, served, serveErr := openPopup(t, 5*time.Second)

		cancelDaemon()

		// New clients must not connect while draining.
		sockDeadline := time.Now().Add(time.Second)
		for time.Now().Before(sockDeadline) {
			if _, err := os.Stat(ipcSock); errors.Is(err, os.ErrNotExist) {
				break
			}

			time.Sleep(10 * time.Millisecond)
		}

		if _, err := os.Stat(ipcSock); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ipc socket %s still exists after shutdown signal: %v", ipcSock, err)
		}

		// The open popup must remain alive rather than getting canceled immediately.
		select {
		case <-served:
			t.Fatalf("daemon exited while popup was still open: %v", *serveErr)
		case <-time.After(150 * time.Millisecond):
		}

		if _, err := master.Write([]byte{escByte}); err != nil {
			t.Fatal(err)
		}

		kind, payload, err := pickeripc.ReadFrame(conn)
		if err != nil || kind != pickeripc.FrameExit {
			t.Fatalf("exit reply = %d, %v; want FrameExit", kind, err)
		}

		code, err := pickeripc.DecodeExit(payload)
		if err != nil || code != 0 {
			t.Fatalf("exit code = %d, %v; want 0", code, err)
		}

		select {
		case <-served:
			if *serveErr != nil {
				t.Fatalf("daemon serve error = %v, want nil", *serveErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("daemon did not exit after open popup closed")
		}
	})

	t.Run("cancels open popup after grace period expires", func(t *testing.T) {
		_, _, conn, cancelDaemon, served, serveErr := openPopup(t, 120*time.Millisecond)

		cancelDaemon()

		kind, _, err := pickeripc.ReadFrame(conn)
		if err != nil || kind != pickeripc.FrameExit {
			t.Fatalf("exit reply after grace expiry = %d, %v; want FrameExit", kind, err)
		}

		select {
		case <-served:
			if *serveErr != nil {
				t.Fatalf("daemon serve error = %v, want nil", *serveErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("daemon did not exit after grace expiry")
		}
	})
}

func TestPickerDaemonSupersedesStalePopupForSameClient(t *testing.T) {
	server := tmuxtest.NewServer(t)
	ctx := t.Context()

	origin := originSession(t, server)
	if _, err := server.NewSession(
		ctx,
		gotmux.NewSessionOptions{Name: "supersede-target", Program: gotmux.Exec("sleep", "300")},
	); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	ipcSock := filepath.Join(root, "picker.sock")
	workspace := resolvePickerTestWorkspace(t, config.DefaultConfig(), app.Locations{
		Socket:          server.Endpoint().SocketPath,
		Repository:      filepath.Join(root, "repository"),
		LeaseRoot:       filepath.Join(root, "leases"),
		History:         historyPath(t, root),
		FinalSaveStatus: "",
		AgentStore:      filepath.Join(root, "agents.json"),
	})

	daemonCtx, cancelDaemon := context.WithCancel(ctx)
	defer cancelDaemon()

	d, err := openPickerDaemon(
		daemonCtx,
		nil,
		workspace,
		ipcSock,
		"",
		true,
		"v-supersede-test",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- d.serve(daemonCtx)
	}()

	t.Cleanup(func() {
		cancelDaemon()

		if serveErr := <-serveDone; serveErr != nil {
			t.Errorf("daemon serve: %v", serveErr)
		}

		_ = d.close()
	})

	waitForIPCSocket(t, ipcSock)

	openClientPopup := func(t *testing.T, client string) (*os.File, *net.UnixConn) {
		t.Helper()

		master, slave := ptytest.Open(t)
		conn := dialIPC(t, ipcSock)
		t.Cleanup(func() { _ = conn.Close() })

		hello := pickeripc.Hello{
			BuildID: "v-supersede-test",
			Width:   100,
			Height:  30,
			Args: []string{
				"pick", "ui",
				"--socket", workspace.Socket,
				"--no-config",
				"--popup-child",
				"--mode", "sesh",
				"--current-session-id", string(origin.ID),
			},
			Env: []string{
				"TERM=xterm-256color",
				"COLORTERM=truecolor",
				clientEnvironment + "=" + client,
			},
		}
		if err := pickeripc.WriteHello(conn, hello, int(slave.Fd()), int(slave.Fd())); err != nil {
			t.Fatal(err)
		}

		kind, _, err := pickeripc.ReadFrame(conn)
		if err != nil || kind != pickeripc.FrameReady {
			t.Fatalf("handshake reply = %d, %v; want FrameReady", kind, err)
		}

		var out bytes.Buffer

		buf := make([]byte, 4096)
		deadline := time.Now().Add(3 * time.Second)
		found := false

		for time.Now().Before(deadline) {
			_ = master.SetReadDeadline(time.Now().Add(20 * time.Millisecond))

			n, _ := master.Read(buf)
			if n > 0 {
				out.Write(buf[:n])

				if bytes.Contains(out.Bytes(), []byte("supersede-target")) {
					found = true

					break
				}
			}
		}

		if !found {
			t.Fatalf("daemon popup did not render supersede-target; got %q", out.String())
		}

		return master, conn
	}

	const client = "/dev/pts/test-client"

	_, firstConn := openClientPopup(t, client)

	// Opening a second popup for the same client (for example after an earlier
	// window-scoped popup was orphaned on another window) must close the first
	// popup cleanly and serve the new one instead of locking the client out.
	secondMaster, secondConn := openClientPopup(t, client)

	_ = firstConn.SetReadDeadline(time.Now().Add(2 * time.Second))

	kind, payload, err := pickeripc.ReadFrame(firstConn)
	if err != nil || kind != pickeripc.FrameExit {
		t.Fatalf("superseded first popup reply = %d, %v; want FrameExit", kind, err)
	}

	code, err := pickeripc.DecodeExit(payload)
	if err != nil || code != 0 {
		t.Fatalf("superseded first popup exit code = %d, %v; want 0", code, err)
	}

	if _, err := secondMaster.Write([]byte{escByte}); err != nil {
		t.Fatal(err)
	}

	_ = secondConn.SetReadDeadline(time.Now().Add(2 * time.Second))

	kind, payload, err = pickeripc.ReadFrame(secondConn)
	if err != nil || kind != pickeripc.FrameExit {
		t.Fatalf("second popup exit reply = %d, %v; want FrameExit", kind, err)
	}

	code, err = pickeripc.DecodeExit(payload)
	if err != nil || code != 0 {
		t.Fatalf("second popup exit code = %d, %v; want 0", code, err)
	}

	// A third popup after the second closes must also open and close cleanly.
	thirdMaster, thirdConn := openClientPopup(t, client)
	if _, err := thirdMaster.Write([]byte{escByte}); err != nil {
		t.Fatal(err)
	}

	_ = thirdConn.SetReadDeadline(time.Now().Add(2 * time.Second))

	kind, payload, err = pickeripc.ReadFrame(thirdConn)
	if err != nil || kind != pickeripc.FrameExit {
		t.Fatalf("third popup exit reply = %d, %v; want FrameExit", kind, err)
	}

	code, err = pickeripc.DecodeExit(payload)
	if err != nil || code != 0 {
		t.Fatalf("third popup exit code = %d, %v; want 0", code, err)
	}
}
