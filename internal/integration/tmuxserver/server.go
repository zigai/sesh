package tmuxserver

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/samber/oops"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/snapshot/model"
)

const (
	LibraryVersion            = "v0.12.0"
	interactiveCommandTimeout = 24 * time.Hour

	OutputBytes = model.MaxArtifactBytes

	// PopupParkingSessionName holds parked persistent popup panes on tmux servers with display-popup -p.
	PopupParkingSessionName = "_sesh_popups"
)

var ErrEndpoint = errors.New("an explicit absolute tmux socket is required")

func IsInternalSession(name string) bool {
	return name == PopupParkingSessionName
}

func SupportsPopupAttach(ctx context.Context, server *gotmux.Server) bool {
	if server == nil {
		return false
	}

	cmd, err := gotmux.NewCommand("list-commands", "display-popup")
	if err != nil {
		return false
	}

	res, err := server.Run(ctx, cmd)
	if err != nil {
		return false
	}

	return bytes.Contains(res.Stdout, []byte("[-p src-pane]"))
}

func Open(socket string) (*gotmux.Server, error) {
	return openWithBinary(socket, serverBinary(socket))
}

// OpenWithEnv resolves the server's own binary from an explicit TMUX value so daemons running
// outside tmux still skip PATH wrappers around tmux.
func OpenWithEnv(socket string, tmuxEnv string) (*gotmux.Server, error) {
	return openWithBinary(socket, serverBinaryFromEnv(socket, tmuxEnv))
}

// OpenNamed runs the same tmux build as the server at socket, so both answer to the same features.
func OpenNamed(socket string, name string, configFile string) (*gotmux.Server, error) {
	return openNamedWithBinary(socket, name, configFile, serverBinary(socket))
}

// OpenNamedWithEnv opens a named tmux server using an explicit TMUX value to resolve the server
// binary directly, skipping PATH wrappers when called from a daemon outside tmux.
func OpenNamedWithEnv(
	socket string,
	name string,
	configFile string,
	tmuxEnv string,
) (*gotmux.Server, error) {
	return openNamedWithBinary(socket, name, configFile, serverBinaryFromEnv(socket, tmuxEnv))
}

// ResolveBinary returns the verified tmux binary backing socket, falling back to PATH.
func ResolveBinary(socket string, tmuxEnv string) (string, error) {
	if tmuxEnv != "" {
		if bin := serverBinaryFromEnv(socket, tmuxEnv); bin != "" {
			return bin, nil
		}
	}

	if bin := serverBinary(socket); bin != "" {
		return bin, nil
	}

	bin, err := exec.LookPath("tmux")
	if err != nil {
		return "", oops.In("tmux").With("operation", "resolve_tmux_binary").Wrap(err)
	}

	return bin, nil
}

func OpenInteractive(socket string) (*gotmux.Server, error) {
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
		return nil, oops.In("tmux").
			Code("endpoint_required").
			With("operation", "open_interactive").
			Wrap(ErrEndpoint)
	}

	var config gotmux.Config

	config.Binary = serverBinary(socket)
	config.SocketPath = socket
	config.ConfigFile = "/dev/null"
	config.Limits = gotmux.DefaultLimits()
	config.Limits.CommandTimeout = interactiveCommandTimeout

	server, err := gotmux.New(config)
	if err != nil {
		return nil, oops.In("tmux").
			With("operation", "open_tmux_endpoint").
			Wrapf(err, "open tmux endpoint")
	}

	return server, nil
}

func openWithBinary(socket string, binary string) (*gotmux.Server, error) {
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
		return nil, oops.In("tmux").
			Code("endpoint_required").
			With("operation", "open").
			Wrap(ErrEndpoint)
	}

	var config gotmux.Config

	config.Binary = binary
	config.SocketPath = socket
	config.ConfigFile = "/dev/null"
	config.Limits = gotmux.DefaultLimits()
	config.Limits.OutputBytes = OutputBytes

	server, err := gotmux.New(config)
	if err != nil {
		return nil, oops.In("tmux").
			With("operation", "open_tmux_endpoint").
			Wrapf(err, "open tmux endpoint")
	}

	return server, nil
}

func openNamedWithBinary(
	socket string,
	name string,
	configFile string,
	binary string,
) (*gotmux.Server, error) {
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
		return nil, oops.In("tmux").
			Code("endpoint_required").
			With("operation", "open_named").
			Wrap(ErrEndpoint)
	}

	var config gotmux.Config

	config.Binary = binary
	config.SocketName = name
	config.ConfigFile = configFile
	config.Limits = gotmux.DefaultLimits()
	config.Limits.CommandTimeout = interactiveCommandTimeout

	server, err := gotmux.New(config)
	if err != nil {
		return nil, oops.In("tmux").
			With("operation", "open_tmux_endpoint").
			Wrapf(err, "open tmux endpoint")
	}

	return server, nil
}
