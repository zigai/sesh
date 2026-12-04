//go:build linux && integration

package picker

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gotmux "github.com/zigai/gotmux/tmux"
	"github.com/zigai/gotmux/tmuxtest"

	"github.com/zigai/sesh/internal/app"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/pickeripc"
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

	d, err := newPickerDaemon(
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

		td, err := newPickerDaemon(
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

		// 1. Direct IPC handshake returns FrameExec targeting win-<hash>-42.
		master, slave := ptytest.Open(t)
		_ = master

		conn := dialIPC(t, taskSock)
		defer func() { _ = conn.Close() }()

		workDir := t.TempDir()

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
				"SESH_OUTER_WINDOW=@42",
				"SESH_OUTER_DIR=" + workDir,
				"SESH_OUTER_TERM=tmux-256color",
				"SESH_POPUP_TTY=/dev/pts/99",
			},
		}
		if err := pickeripc.WriteHello(conn, hello, int(slave.Fd()), int(slave.Fd())); err != nil {
			t.Fatal(err)
		}

		kind, payload, err := pickeripc.ReadFrame(conn)
		if err != nil || kind != pickeripc.FrameExec {
			t.Fatalf("reply = %d, %v; want FrameExec (%d)", kind, err, pickeripc.FrameExec)
		}

		plan, err := pickeripc.DecodeExec(payload)
		if err != nil {
			t.Fatalf("DecodeExec: %v", err)
		}

		wantSession := task.WindowPopupSessionName(taskWorkspace.Socket, "@42")

		joined := strings.Join(plan.Argv, " ")
		for _, want := range []string{"-L " + popupSocket, "attach-session -d -t =" + wantSession} {
			if !strings.Contains(joined, want) {
				t.Fatalf("exec argv = %q, missing %q", joined, want)
			}
		}

		// 2. C shim receives FrameExec, execs tmux attach-session, and detaches on C-p.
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
			"SESH_OUTER_WINDOW=@42",
			"SESH_OUTER_DIR="+workDir,
			"SESH_OUTER_TERM=xterm-ghostty",
		)

		if err := shimCmd.Start(); err != nil {
			t.Fatalf("start C shim for task popup: %v", err)
		}

		_ = shimSlave.Close()

		popupSrv, err := tmuxserver.OpenNamed(
			server.Endpoint().SocketPath,
			popupSocket,
			"/dev/null",
		)
		if err != nil {
			t.Fatalf("open popup server: %v", err)
		}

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

		// 3. Orphan pruning removes dead @42 session while preserving task-* sessions.
		if _, err := popupSrv.NewSession(
			ctx,
			gotmux.NewSessionOptions{Name: "task-keep", Program: gotmux.Exec("sleep", "60")},
		); err != nil {
			t.Fatal(err)
		}

		if err := task.PruneOrphanedPopups(ctx, server, popupSrv); err != nil {
			t.Fatalf("PruneOrphanedPopups: %v", err)
		}

		sessions, err := popupSrv.Sessions(ctx)
		if err != nil {
			t.Fatal(err)
		}

		haveOrphan := false
		haveTask := false

		for _, s := range sessions {
			if s.Name == wantSession {
				haveOrphan = true
			}

			if s.Name == "task-keep" {
				haveTask = true
			}
		}

		if haveOrphan {
			t.Fatalf("orphan popup session %q was not pruned", wantSession)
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
