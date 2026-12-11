//go:build linux || darwin

package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/config"
)

const (
	defaultSSHArgCapacity = 16

	maxDiagnosticsBytes = 32 << 10
	defaultConnect      = 10 * time.Second
	defaultHeartbeat    = 15 * time.Second
	defaultAction       = 2 * time.Minute
)

const (
	ConnectionErrorAuthUnavailable       = "auth_unavailable"
	ConnectionErrorHostKeyRequired       = "host_key_required"
	ConnectionErrorTimeout               = "timeout"
	ConnectionErrorRemotePeerUnavailable = "remote_peer_unavailable"
	ConnectionErrorIncompatibleProtocol  = "incompatible_protocol"
	ConnectionErrorPeerMismatch          = "peer_mismatch"
	ConnectionErrorCacheCapacity         = "cache_capacity"
	ConnectionErrorStale                 = "stale"
	ConnectionErrorUnavailable           = "unavailable"
)

var (
	ErrConnectionUnavailable = errors.New("SSH connection unavailable")
	ErrRemoteDisabled        = errors.New("remote sessions are disabled")
	ErrConnectionChanged     = errors.New("remote connection configuration changed")
	ErrConnectionMissing     = errors.New("remote connection is not configured")
	ErrSSHAuthUnavailable    = errors.New("SSH authentication unavailable")
	ErrSSHHostKeyRequired    = errors.New("SSH host key acceptance required")
	ErrRemotePeerUnavailable = errors.New("remote peer entry point unavailable")
	ErrForwardingFailed      = errors.New("SSH reverse forwarding failed")
	errNilCommand            = errors.New("SSH command is not configured")
)

var connectionErrorCodes = []string{
	ConnectionErrorAuthUnavailable,
	ConnectionErrorHostKeyRequired,
	ConnectionErrorTimeout,
	ConnectionErrorRemotePeerUnavailable,
	ConnectionErrorIncompatibleProtocol,
	ConnectionErrorPeerMismatch,
	ConnectionErrorCacheCapacity,
	ConnectionErrorStale,
	ConnectionErrorUnavailable,
}

type SocketForward struct {
	RemotePath string
	LocalPath  string
}

type SSHCommandOptions struct {
	Interactive bool
	Forward     []SocketForward
	Command     func(ctx context.Context, executable string, arguments ...string) *exec.Cmd
}

type DiagnosticsBuffer struct {
	//exhaustruct:optional
	mu       sync.Mutex
	buffer   bytes.Buffer
	maxBytes int
}

func NewDiagnosticsBuffer(maxBytes int) *DiagnosticsBuffer {
	return &DiagnosticsBuffer{buffer: bytes.Buffer{}, maxBytes: maxBytes}
}

func (b *DiagnosticsBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if remaining := b.maxBytes - b.buffer.Len(); remaining > 0 {
		b.buffer.Write(data[:min(len(data), remaining)])
	}

	return len(data), nil
}

func (b *DiagnosticsBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.String()
}

func ParsedDuration(value string, fallback time.Duration) time.Duration {
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}

	return parsed
}

func ConnectionDigest(connection config.RemoteConnectionConfig) string {
	encoded, err := json.Marshal(struct {
		ID         string `json:"id"`
		Host       string `json:"host"`
		PeerPath   string `json:"peerPath"`
		TmuxSocket string `json:"tmuxSocket"`
	}{
		ID:         connection.ID,
		Host:       connection.Host,
		PeerPath:   connection.ResolvedSeshPath(),
		TmuxSocket: connection.TmuxSocket,
	})
	if err != nil {
		panic(fmt.Sprintf("encoding string-only connection digest failed: %v", err))
	}

	digest := sha256.Sum256(encoded)

	return hex.EncodeToString(digest[:])
}

func FindConnection(remote config.RemoteConfig, id string) (config.RemoteConnectionConfig, error) {
	for _, connection := range remote.Connections {
		if connection.ID == id {
			return connection, nil
		}
	}

	return config.RemoteConnectionConfig{}, oops.In("remote").
		With("operation", "find_connection").
		With("connection_id", id).
		Wrap(ErrConnectionMissing)
}

func PeerEntryPoint(connection config.RemoteConnectionConfig, channel Channel) []string {
	return []string{connection.ResolvedSeshPath(), channelCommand, peerCommand, string(channel)}
}

func NewSSHCommand(
	ctx context.Context,
	remote config.RemoteConfig,
	connection config.RemoteConnectionConfig,
	opts SSHCommandOptions,
	remoteCommand ...string,
) (*exec.Cmd, error) {
	if strings.HasPrefix(connection.Host, "-") || strings.TrimSpace(connection.Host) == "" {
		return nil, oops.In("remote").
			With("operation", "new_ssh_command").
			With("host", connection.Host).
			Wrap(ErrInvalidFrame)
	}

	arguments := make([]string, 0, defaultSSHArgCapacity)

	if opts.Interactive {
		arguments = append(arguments, "-t")
	} else {
		arguments = append(arguments, "-T", "-o", "BatchMode=yes")
	}

	connectTimeout := ParsedDuration(remote.ConnectTimeout, defaultConnect)
	heartbeat := ParsedDuration(remote.HeartbeatInterval, defaultHeartbeat)

	arguments = append(
		arguments,
		"-o", "ConnectTimeout="+strconv.Itoa(max(int(connectTimeout.Seconds()), 1)),
		"-o", "ServerAliveInterval="+strconv.Itoa(max(int(heartbeat.Seconds()), 1)),
		"-o", "ServerAliveCountMax=3",
	)

	if len(opts.Forward) == 0 {
		arguments = append(arguments, "-o", "ClearAllForwardings=yes")
	} else {
		arguments = append(
			arguments,
			"-o", "ExitOnForwardFailure=yes",
			"-o", "StreamLocalBindUnlink=no",
		)

		for _, forward := range opts.Forward {
			if !validSocketPath(forward.RemotePath) || !validSocketPath(forward.LocalPath) {
				return nil, oops.In("remote").
					With("operation", "new_ssh_command").
					Wrap(ErrUnsafePath)
			}

			arguments = append(arguments, "-R", forward.RemotePath+":"+forward.LocalPath)
		}
	}

	arguments = append(arguments, "--", connection.Host, remoteShellCommand(remoteCommand))

	command := opts.Command
	if command == nil {
		command = exec.CommandContext
	}

	executable := remote.SSHPath
	if executable == "" {
		executable = "ssh"
	}

	return command(ctx, executable, arguments...), nil
}

func ShellJoin(arguments []string) string {
	quoted := make([]string, len(arguments))

	for index, argument := range arguments {
		quoted[index] = shellQuote(argument)
	}

	return strings.Join(quoted, " ")
}

func ClassifySSHFailure(ctxErr error, diagnostics string) error {
	if errors.Is(ctxErr, context.Canceled) {
		return context.Canceled
	}

	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}

	message := strings.ToLower(diagnostics)

	switch {
	case strings.Contains(message, "host key verification failed"),
		strings.Contains(message, "remote host identification has changed"),
		strings.Contains(message, "authenticity of host"):
		return ErrSSHHostKeyRequired
	case strings.Contains(message, "permission denied"),
		strings.Contains(message, "authentication failed"),
		strings.Contains(message, "too many authentication failures"),
		strings.Contains(message, "no supported authentication methods"):
		return ErrSSHAuthUnavailable
	case strings.Contains(message, "connection timed out"),
		strings.Contains(message, "operation timed out"),
		strings.Contains(message, "connection refused"):
		return context.DeadlineExceeded
	case strings.Contains(message, "command not found"),
		strings.Contains(message, "no such file or directory"),
		strings.Contains(message, ": not found"):
		return ErrRemotePeerUnavailable
	case strings.Contains(message, strings.ToLower(ErrUnsupportedProtocol.Error())),
		strings.Contains(message, strings.ToLower(ErrInvalidFrame.Error())):
		// A peer on another protocol version rejects the first frame and exits with this message.
		return ErrUnsupportedProtocol
	case strings.Contains(message, "remote port forwarding failed"),
		strings.Contains(message, "cannot listen to port"),
		strings.Contains(message, "address already in use"):
		return ErrForwardingFailed
	default:
		return ErrConnectionUnavailable
	}
}

func ConnectionErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrInvocationNotFound):
		return ""
	case errors.Is(err, ErrPeerMismatch):
		return ConnectionErrorPeerMismatch
	case errors.Is(err, ErrCatalogCapacity):
		return ConnectionErrorCacheCapacity
	case errors.Is(err, ErrUnsupportedProtocol),
		errors.Is(err, ErrInvalidFrame),
		errors.Is(err, ErrFrameTooLarge):
		return ConnectionErrorIncompatibleProtocol
	case errors.Is(err, context.DeadlineExceeded):
		return ConnectionErrorTimeout
	case errors.Is(err, ErrSSHHostKeyRequired):
		return ConnectionErrorHostKeyRequired
	case errors.Is(err, ErrSSHAuthUnavailable):
		return ConnectionErrorAuthUnavailable
	case errors.Is(err, ErrRemotePeerUnavailable):
		return ConnectionErrorRemotePeerUnavailable
	default:
		return ConnectionErrorUnavailable
	}
}

func FinishCommand(
	ctx context.Context,
	command *exec.Cmd,
	stdout io.Closer,
	diagnostics *DiagnosticsBuffer,
) error {
	if command == nil {
		return errNilCommand
	}

	var result error

	if stdout != nil {
		if err := stdout.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			result = errors.Join(
				result,
				ErrConnectionUnavailable,
				oops.In("remote").With("operation", "finish_command").Wrap(err),
			)
		}
	}

	if command.Process != nil {
		if err := command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			result = errors.Join(
				result,
				ErrConnectionUnavailable,
				oops.In("remote").With("operation", "finish_command").Wrap(err),
			)
		}
	}

	waitErr := command.Wait()

	if ctx.Err() != nil {
		return errors.Join(
			oops.In("remote").With("operation", "finish_command").Wrap(ctx.Err()),
			result,
		)
	}

	if waitErr != nil && !errors.Is(waitErr, context.Canceled) &&
		!errors.Is(waitErr, os.ErrProcessDone) {
		result = errors.Join(
			result,
			ClassifySSHFailure(nil, diagnostics.String()),
			oops.In("remote").With("operation", "finish_command").Wrap(waitErr),
		)
	}

	return result
}

func remoteShellCommand(remoteCommand []string) string {
	if len(remoteCommand) == 0 {
		return ""
	}

	executable := shellQuote(remoteCommand[0])

	// The remote shell expands a leading ~/ only when it is unquoted; sesh_path
	// accepts ~/ like the other sesh path settings.
	if rest, ok := strings.CutPrefix(remoteCommand[0], "~/"); ok && rest != "" {
		executable = "~/" + shellQuote(rest)
	}

	if len(remoteCommand) == 1 {
		return executable
	}

	return executable + " " + ShellJoin(remoteCommand[1:])
}

func shellQuote(argument string) string {
	return "'" + strings.ReplaceAll(argument, "'", `'\''`) + "'"
}
