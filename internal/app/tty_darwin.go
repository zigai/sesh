//go:build darwin

package app

import (
	"context"
	"io"
	"os/exec"
	"strings"
)

func PopupClientTTY(ctx context.Context, input any) string {
	reader, ok := input.(io.Reader)
	if !ok {
		return ""
	}

	cmd := exec.CommandContext(ctx, "/usr/bin/tty")
	cmd.Stdin = reader

	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	target := strings.TrimSpace(string(out))
	if !strings.HasPrefix(target, "/dev/") {
		return ""
	}

	return target
}
