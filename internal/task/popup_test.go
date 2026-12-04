package task

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zigai/sesh/internal/config"
)

func TestDirPopupSessionNameIsDeterministicAcrossSymlinks(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	realDir := filepath.Join(base, "real")

	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}

	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	realName := DirPopupSessionName(realDir)
	linkName := DirPopupSessionName(linkDir)

	if !strings.HasPrefix(realName, popupDirSessionPrefix) ||
		len(realName) != len(popupDirSessionPrefix)+8 {
		t.Fatalf("unexpected DirPopupSessionName %q", realName)
	}

	if realName != linkName {
		t.Fatalf("symlink name %q != real name %q", linkName, realName)
	}
}

func TestResolvePopupTermFallbacks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{"", "xterm-256color"},
		{"tmux-256color", "xterm-256color"},
		{"screen-256color", "xterm-256color"},
		{"xterm-kitty", "xterm-kitty"},
		{"xterm-ghostty", "xterm-ghostty"},
	}

	for _, tt := range tests {
		if got := ResolvePopupTerm(tt.in); got != tt.want {
			t.Fatalf("ResolvePopupTerm(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestScopedPopupSessionName(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	socket := "/tmp/tmux-1000/default"

	winName := ScopedPopupSessionName(config.PopupScopeWindow, socket, "@12", "$3", dir)
	if !strings.HasPrefix(winName, popupWinSessionPrefix) || !strings.HasSuffix(winName, "-12") {
		t.Fatalf("window scope session = %q, want win-<hash>-12", winName)
	}

	otherWin := ScopedPopupSessionName(config.PopupScopeWindow, socket, "@13", "$3", dir)
	if otherWin == winName {
		t.Fatalf("different windows shared popup session %q", winName)
	}

	sessName := ScopedPopupSessionName(config.PopupScopeSession, socket, "@12", "$3", dir)
	if !strings.HasPrefix(sessName, popupSesSessionPrefix) || !strings.HasSuffix(sessName, "-3") {
		t.Fatalf("session scope session = %q, want sess-<hash>-3", sessName)
	}

	dirName := ScopedPopupSessionName(config.PopupScopeDirectory, socket, "@12", "$3", dir)
	if dirName != DirPopupSessionName(dir) {
		t.Fatalf("directory scope session = %q, want %q", dirName, DirPopupSessionName(dir))
	}

	fallback := ScopedPopupSessionName(config.PopupScopeWindow, socket, "", "$3", dir)
	if fallback != DirPopupSessionName(dir) {
		t.Fatalf("empty window fallback = %q, want %q", fallback, DirPopupSessionName(dir))
	}
}
