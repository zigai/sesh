//go:build linux || darwin

package remote

import (
	"errors"
	"slices"
	"testing"
)

var errTestBinaryMissing = errors.New("binary not found")

func TestValidateOpenTarget(t *testing.T) {
	t.Parallel()

	valid := []OpenTarget{
		{Target: "/home/alice/shots/frame.png"},
		{Target: "~/shots/frame.png"},
		{Target: "/home/alice/project/main.go", Line: 42},
		{Target: "/home/alice/project/main.go", Line: 42, Column: 7},
		{Target: "https://example.com/pr/12"},
		{Target: "http://127.0.0.1:8080/health"},
	}

	for _, target := range valid {
		if err := ValidateOpenTarget(target); err != nil {
			t.Fatalf("ValidateOpenTarget(%+v) = %v, want nil", target, err)
		}
	}

	invalid := []OpenTarget{
		{Target: ""},
		{Target: "relative/path.png"},
		{Target: "file:///etc/passwd"},
		{Target: "ssh://host/path"},
		{Target: "/home/alice/bad\npath"},
		{Target: "/home/alice/main.go", Line: -1},
		{Target: "/home/alice/main.go", Line: 0, Column: 5},
		{Target: "/home/alice/main.go", Line: 10, Column: -1},
	}

	for _, target := range invalid {
		if err := ValidateOpenTarget(target); !errors.Is(err, ErrBridgeInvalidFrame) {
			t.Fatalf("ValidateOpenTarget(%+v) = %v, want %v", target, err, ErrBridgeInvalidFrame)
		}
	}
}

func TestFormatSFTPURLPercentEncodesPathAndRejectsBadHost(t *testing.T) {
	t.Parallel()

	got, err := FormatSFTPURL("workstation", "/home/alice/my shots/frame #1?.png")
	if err != nil {
		t.Fatalf("FormatSFTPURL() error = %v", err)
	}

	want := "sftp://workstation/home/alice/my%20shots/frame%20%231%3F.png"
	if got != want {
		t.Fatalf("FormatSFTPURL() = %q, want %q", got, want)
	}

	for _, badHost := range []string{"", "-oProxyCommand=id", "host with space", "host/slash"} {
		_, err := FormatSFTPURL(badHost, "/etc/hostname")
		if !errors.Is(err, ErrBridgeInvalidFrame) {
			t.Fatalf("FormatSFTPURL(%q) error = %v, want %v", badHost, err, ErrBridgeInvalidFrame)
		}
	}
}

func TestOpenCommandPrefersOpenRemoteAndFallsBackToSFTP(t *testing.T) {
	t.Parallel()

	foundOpener := func(name string) (string, error) {
		if name == "open-remote" {
			return "/usr/local/bin/open-remote", nil
		}

		return "", errTestBinaryMissing
	}
	missingOpener := func(string) (string, error) {
		return "", errTestBinaryMissing
	}

	program, args, err := OpenCommand(
		"workstation",
		OpenTarget{Target: "/home/alice/app.go", Line: 18, Column: 4},
		foundOpener,
	)
	if err != nil {
		t.Fatalf("OpenCommand(open-remote) error = %v", err)
	}

	if program != "/usr/local/bin/open-remote" ||
		!slices.Equal(args, []string{"workstation", "/home/alice/app.go", "18", "4"}) {
		t.Fatalf("OpenCommand(open-remote) = (%q, %v)", program, args)
	}

	program, args, err = OpenCommand(
		"workstation",
		OpenTarget{Target: "/home/alice/my shots/frame.png"},
		missingOpener,
	)
	if err != nil {
		t.Fatalf("OpenCommand(fallback) error = %v", err)
	}

	if program != "xdg-open" ||
		!slices.Equal(args, []string{"sftp://workstation/home/alice/my%20shots/frame.png"}) {
		t.Fatalf("OpenCommand(fallback) = (%q, %v)", program, args)
	}

	program, args, err = OpenCommand(
		"workstation",
		OpenTarget{Target: "https://example.com/report"},
		foundOpener,
	)
	if err != nil {
		t.Fatalf("OpenCommand(url) error = %v", err)
	}

	if program != "xdg-open" || !slices.Equal(args, []string{"https://example.com/report"}) {
		t.Fatalf("OpenCommand(url) = (%q, %v)", program, args)
	}
}
