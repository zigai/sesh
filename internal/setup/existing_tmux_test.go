package setup_test

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zigai/sesh/internal/setup"
)

func writeUnitFixture(t *testing.T, path string, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDetectExistingTmuxServiceParsesDropInResetAndSpecifiers(t *testing.T) {
	runtimeDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("HOME", homeDir)

	userDir := filepath.Join(t.TempDir(), "user")
	sysDir := filepath.Join(t.TempDir(), "system")

	writeUnitFixture(
		t,
		filepath.Join(sysDir, setup.ExistingTmuxServiceName),
		"[Service]\nExecStart=/usr/bin/tmux -S /old/ignored.sock -D\n",
	)
	writeUnitFixture(
		t,
		filepath.Join(userDir, setup.ExistingTmuxServiceName),
		"[Service]\nExecStart=/usr/bin/tmux -S %t/base.sock -D\n",
	)
	writeUnitFixture(
		t,
		filepath.Join(userDir, setup.ExistingTmuxServiceName+".d", "10-override.conf"),
		"[Service]\nExecStart=\nExecStart=-@/usr/bin/tmux tmux -f %h/.tmux.conf \\\n  -S '%t/override%%1$$.sock' -D\n",
	)

	got, found, err := setup.DetectExistingTmuxService(
		[]string{userDir, sysDir},
		"/fallback/default",
	)
	if err != nil {
		t.Fatalf("DetectExistingTmuxService failed: %v", err)
	}

	if !found {
		t.Fatal("expected existing tmux.service to be detected")
	}

	wantSocket := filepath.Join(runtimeDir, "override%1$.sock")
	if got.SocketPath != wantSocket {
		t.Fatalf("SocketPath = %q, want %q", got.SocketPath, wantSocket)
	}

	if got.UnitPath != filepath.Join(userDir, setup.ExistingTmuxServiceName) {
		t.Fatalf("UnitPath = %q, want user unit", got.UnitPath)
	}
}

func TestDetectExistingTmuxServiceStopsAtDevNullMask(t *testing.T) {
	t.Parallel()

	userDir := filepath.Join(t.TempDir(), "user")
	sysDir := filepath.Join(t.TempDir(), "system")

	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}

	maskPath := filepath.Join(userDir, setup.ExistingTmuxServiceName)
	if err := os.Symlink("/dev/null", maskPath); err != nil {
		t.Fatal(err)
	}

	writeUnitFixture(
		t,
		filepath.Join(sysDir, setup.ExistingTmuxServiceName),
		"[Service]\nExecStart=/usr/bin/tmux -S /tmp/lower.sock -D\n",
	)

	_, found, err := setup.DetectExistingTmuxService([]string{userDir, sysDir}, "/fallback/default")
	if err != nil {
		t.Fatalf("DetectExistingTmuxService failed: %v", err)
	}

	if found {
		t.Fatal("masked tmux.service must stop search without falling through")
	}
}

func TestDetectExistingTmuxServiceExtractsSocketVariantsAndFallback(t *testing.T) {
	tmuxTmp := t.TempDir()
	t.Setenv("TMUX_TMPDIR", tmuxTmp)

	uidDir := filepath.Join(tmuxTmp, "tmux-"+strconv.Itoa(os.Getuid()))

	cases := []struct {
		name string
		unit string
		want string
	}{
		{
			name: "short_S_inline",
			unit: "[Service]\nExecStart=/usr/bin/tmux -S/tmp/inline.sock -D\n",
			want: "/tmp/inline.sock",
		},
		{
			name: "short_L_name",
			unit: "[Service]\nExecStart=/usr/bin/tmux -L work -D\n",
			want: filepath.Join(uidDir, "work"),
		},
		{
			name: "long_socket_flag",
			unit: "[Service]\nExecStart=/usr/local/bin/wrapper --socket=/run/user/1000/custom.sock\n",
			want: "/run/user/1000/custom.sock",
		},
		{
			name: "exec_start_post_socket",
			unit: "[Service]\nExecStart=/usr/bin/tmux -D\n" +
				"ExecStartPost=/usr/local/bin/sesh daemon wait-ready --socket /run/user/1000/post.sock\n",
			want: "/run/user/1000/post.sock",
		},
		{
			name: "default_fallback",
			unit: "[Service]\nExecStart=/usr/bin/tmux -D\n",
			want: "/fallback/default",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			writeUnitFixture(t, filepath.Join(dir, setup.ExistingTmuxServiceName), testCase.unit)

			got, found, err := setup.DetectExistingTmuxService(
				[]string{dir},
				"/fallback/default",
			)
			if err != nil {
				t.Fatalf("DetectExistingTmuxService failed: %v", err)
			}

			if !found {
				t.Fatal("expected tmux.service to be found")
			}

			if got.SocketPath != testCase.want {
				t.Fatalf("SocketPath = %q, want %q", got.SocketPath, testCase.want)
			}
		})
	}
}
