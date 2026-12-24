//go:build linux || darwin

package picker

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/tui"
)

const (
	handoffMaxBytes      = 256 * 1024
	handoffMaxAgentViews = 256
)

var errPickerHandoffInvalid = errors.New("invalid popup handoff")

func createPopupHandoff() (string, func(), error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(dir) {
		dir = ""
	}

	file, err := os.CreateTemp(dir, "sesh-picker-*.handoff")
	if err != nil {
		return "", nil, oops.In("cli").With("operation", "create_picker_handoff").Wrap(err)
	}

	path := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", nil, oops.In("cli").With("operation", "create_picker_handoff").Wrap(err)
	}

	return path, func() { _ = os.Remove(path) }, nil
}

func replayPickerKey(
	ctx context.Context,
	server *gotmux.Server,
	key string,
	clientName string,
) error {
	if key == "" {
		return nil
	}

	if key != tui.ReplayKeyFloatingTerminal || clientName == "" || server == nil {
		return oops.In("cli").With("operation", "replay_picker_key").Wrap(errPickerHandoffInvalid)
	}

	client, err := server.ClientHandle(gotmux.ClientName(clientName))
	if err != nil {
		return oops.In("cli").With("operation", "replay_picker_key").Wrap(err)
	}

	if err := server.Batch().SendClientKey(client, gotmux.Key(key)).Run(ctx); err != nil {
		return oops.In("cli").With("operation", "replay_picker_key").Wrap(err)
	}

	return nil
}
