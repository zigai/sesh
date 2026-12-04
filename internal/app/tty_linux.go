//go:build linux

package app

import (
	"context"
	"os"
	"strconv"
	"strings"
)

func PopupClientTTY(_ context.Context, input any) string {
	type fder interface{ Fd() uintptr }

	f, ok := input.(fder)
	if !ok {
		return ""
	}

	target, err := os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(f.Fd()), 10))
	if err != nil || !strings.HasPrefix(target, "/dev/") {
		return ""
	}

	return target
}
