//go:build linux || darwin

package pickeripc

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/sys/unix"
)

func TestHelloRoundTripWithFDPassing(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := unixSocketPair(t)
	defer func() { _ = clientConn.Close() }()
	defer func() { _ = serverConn.Close() }()

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = inR.Close() }()
	defer func() { _ = inW.Close() }()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = outR.Close() }()
	defer func() { _ = outW.Close() }()

	want := Hello{
		BuildID:            "v0.2.0-abc123",
		Width:              140,
		Height:             38,
		LaunchedAtUnixNano: 1790000000123456789,
		Args: []string{
			"pick",
			"ui",
			"--socket",
			"/tmp/tmux-1000/default",
			"--mode",
			"agents",
		},
		Env: []string{
			"TERM=xterm-256color",
			"COLORTERM=truecolor",
			"SESH_TMUX_CLIENT=/dev/pts/1",
		},
	}

	errCh := make(chan error, 1)

	go func() {
		errCh <- WriteHello(clientConn, want, int(inR.Fd()), int(outW.Fd()))
	}()

	got, gotIn, gotOut, err := ReadHello(serverConn)
	if err != nil {
		t.Fatalf("ReadHello: %v", err)
	}

	defer func() { _ = gotIn.Close() }()
	defer func() { _ = gotOut.Close() }()

	if sendErr := <-errCh; sendErr != nil {
		t.Fatalf("WriteHello: %v", sendErr)
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hello = %+v, want %+v", got, want)
	}

	if _, err := inW.WriteString("ping"); err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 4)
	if _, err := gotIn.Read(buf); err != nil || string(buf) != "ping" {
		t.Fatalf("received stdin fd read = %q, %v; want ping", buf, err)
	}

	if _, err := gotOut.WriteString("pong"); err != nil {
		t.Fatal(err)
	}

	if _, err := outR.Read(buf); err != nil || string(buf) != "pong" {
		t.Fatalf("received stdout fd read = %q, %v; want pong", buf, err)
	}
}

func TestControlFramesAndSocketPath(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := unixSocketPair(t)
	defer func() { _ = clientConn.Close() }()
	defer func() { _ = serverConn.Close() }()

	if err := WriteFrame(clientConn, FrameResize, EncodeResize(180, 48)); err != nil {
		t.Fatal(err)
	}

	kind, payload, err := ReadFrame(serverConn)
	if err != nil {
		t.Fatal(err)
	}

	if kind != FrameResize {
		t.Fatalf("frame kind = %d, want %d", kind, FrameResize)
	}

	w, h, err := DecodeResize(payload)
	if err != nil || w != 180 || h != 48 {
		t.Fatalf("resize = %dx%d (%v), want 180x48", w, h, err)
	}

	if err := WriteFrame(serverConn, FrameExit, EncodeExit(7)); err != nil {
		t.Fatal(err)
	}

	kind, payload, err = ReadFrame(clientConn)
	if err != nil || kind != FrameExit {
		t.Fatalf("exit frame = %d (%v), want FrameExit", kind, err)
	}

	code, err := DecodeExit(payload)
	if err != nil || code != 7 {
		t.Fatalf("exit code = %d (%v), want 7", code, err)
	}

	wantExec := ExecPlan{
		Argv: []string{
			"/usr/bin/tmux",
			"-u",
			"-L",
			"sesh-popup",
			"attach-session",
			"-d",
			"-t",
			"=win-1234-1",
		},
		Env: []string{"TERM=xterm-ghostty", "TMUX", "TMUX_PANE"},
	}

	encodedExec, err := EncodeExec(wantExec)
	if err != nil {
		t.Fatalf("EncodeExec: %v", err)
	}

	if err := WriteFrame(serverConn, FrameExec, encodedExec); err != nil {
		t.Fatal(err)
	}

	kind, payload, err = ReadFrame(clientConn)
	if err != nil || kind != FrameExec {
		t.Fatalf("exec frame = %d (%v), want FrameExec", kind, err)
	}

	gotExec, err := DecodeExec(payload)
	if err != nil || !reflect.DeepEqual(gotExec, wantExec) {
		t.Fatalf("DecodeExec = %+v (%v), want %+v", gotExec, err, wantExec)
	}

	if _, err := EncodeExec(ExecPlan{Argv: nil, Env: nil}); err == nil {
		t.Fatal("EncodeExec accepted empty argv")
	}

	path := SocketPath("/run/user/1000", "/tmp/tmux-1000/default")
	if filepath.Dir(path) != "/run/user/1000" || len(path) >= 108 {
		t.Fatalf("SocketPath = %q (len %d)", path, len(path))
	}
}

func unixSocketPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}

	unix.CloseOnExec(fds[0])
	unix.CloseOnExec(fds[1])

	f0 := os.NewFile(uintptr(fds[0]), "sock0")
	f1 := os.NewFile(uintptr(fds[1]), "sock1")

	defer func() { _ = f0.Close() }()
	defer func() { _ = f1.Close() }()

	c0, err := net.FileConn(f0)
	if err != nil {
		t.Fatal(err)
	}

	c1, err := net.FileConn(f1)
	if err != nil {
		_ = c0.Close()

		t.Fatal(err)
	}

	u0, ok0 := c0.(*net.UnixConn)
	u1, ok1 := c1.(*net.UnixConn)

	if !ok0 || !ok1 {
		t.Fatalf("FileConn returned %T / %T, want *net.UnixConn", c0, c1)
	}

	return u0, u1
}
