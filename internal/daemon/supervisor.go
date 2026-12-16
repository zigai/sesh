package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"
)

var (
	ErrSocketRequired = errors.New("an explicit absolute tmux socket is required")
	ErrStopGrace      = errors.New("tmux supervisor stop grace must be positive")
	ErrPrepare        = errors.New("prepare foreground tmux server")
	ErrStart          = errors.New("start foreground tmux server")
	ErrWait           = errors.New("wait for foreground tmux server")
	ErrStopIncomplete = errors.New("foreground tmux server did not stop within its grace period")
	ErrSupervisorUsed = errors.New("foreground process supervisor is single-use")
)

type foregroundProcess interface {
	Start() error
	Wait() error
	Signal(signal os.Signal) error
	Kill() error
}

type prepareForegroundProcess func(ctx context.Context) (foregroundProcess, error)

type commandProcess struct{ command *exec.Cmd }

type Supervisor struct {
	prepare    prepareForegroundProcess
	stopGrace  time.Duration
	binary     string
	socket     string
	configFile string
	//exhaustruct:optional
	mu   sync.Mutex
	used bool
}

func (p *commandProcess) Start() error {
	if err := p.command.Start(); err != nil {
		return oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "start_process").
			Wrap(err)
	}

	return nil
}

func (p *commandProcess) Wait() error {
	if err := p.command.Wait(); err != nil {
		return oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "wait_process").
			Wrap(err)
	}

	return nil
}

func (p *commandProcess) Signal(signal os.Signal) error {
	if err := p.command.Process.Signal(signal); err != nil {
		return oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "signal_process").
			Wrap(err)
	}

	return nil
}

func (p *commandProcess) Kill() error {
	if err := p.command.Process.Kill(); err != nil {
		return oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "kill_process").
			Wrap(err)
	}

	return nil
}

func newSupervisor(prepare prepareForegroundProcess, stopGrace time.Duration) (*Supervisor, error) {
	if prepare == nil {
		return nil, oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "new_supervisor").
			Wrap(ErrPrepare)
	}

	if stopGrace <= 0 {
		return nil, oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "new_supervisor").
			Wrap(ErrStopGrace)
	}

	return &Supervisor{
		prepare:    prepare,
		stopGrace:  stopGrace,
		binary:     "",
		socket:     "",
		configFile: "",
		used:       false,
	}, nil
}

func NewTmuxSupervisor(
	binary string, socket string, configFile string,
	stopGrace time.Duration,
) (*Supervisor, error) {
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
		return nil, oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "new_tmux_supervisor").
			Wrap(ErrSocketRequired)
	}

	if stopGrace <= 0 {
		return nil, oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "new_tmux_supervisor").
			Wrap(ErrStopGrace)
	}

	server, err := gotmux.New(gotmux.Config{
		Binary:     binary,
		SocketPath: socket,
		SocketName: "",
		ConfigFile: configFile,
		Env:        nil,
		Dir:        "",
		Limits: gotmux.Limits{
			CommandTimeout: 0,
			OutputBytes:    0,
			InputBytes:     0,
			Concurrent:     0,
		},
		UTF8:             gotmux.UTF8Default,
		Colors256:        false,
		TerminalFeatures: nil,
		LogLevel:         gotmux.LogLevelNone,
		LoginShell:       false,
	})
	if err != nil {
		return nil, oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "new_tmux_supervisor").
			Wrap(err)
	}

	supervisor, err := newSupervisor(func(ctx context.Context) (foregroundProcess, error) {
		if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
			return nil, oops.In("daemon").
				Code("supervisor_failed").
				With("operation", "prepare_tmux_socket_directory").
				Wrap(err)
		}

		command, err := server.PrepareForegroundServer(context.WithoutCancel(ctx))
		if err != nil {
			return nil, oops.In("daemon").
				Code("supervisor_failed").
				With("operation", "prepare_tmux_server").
				Wrap(err)
		}

		return &commandProcess{command: command}, nil
	}, stopGrace)
	if err != nil {
		return nil, err
	}

	supervisor.binary, supervisor.socket, supervisor.configFile = binary, socket, configFile

	return supervisor, nil
}

func (s *Supervisor) Run(ctx context.Context) error {
	s.mu.Lock()
	if s.used {
		s.mu.Unlock()

		return oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "run_supervisor").
			Wrap(ErrSupervisorUsed)
	}

	s.used = true
	s.mu.Unlock()

	if err := context.Cause(ctx); err != nil {
		return oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "run_supervisor").
			Wrap(err)
	}

	process, err := s.prepare(ctx)
	if err != nil {
		return oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "run_supervisor").
			Wrap(errors.Join(ErrPrepare, err))
	}

	if err := context.Cause(ctx); err != nil {
		return oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "run_supervisor").
			Wrap(err)
	}

	if err := process.Start(); err != nil {
		return oops.In("daemon").
			Code("supervisor_failed").
			With("operation", "start").
			Wrap(errors.Join(ErrStart, err))
	}

	s.logStarted(ctx, process)

	waited := make(chan error, 1)
	go func() { waited <- process.Wait() }()

	select {
	case waitErr := <-waited:
		return classifyWait(waitErr, false)
	case <-ctx.Done():
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "daemon").
		Str("operation", "stop").
		Str("status", "started").
		Int64("stop_grace_ms", s.stopGrace.Milliseconds()).
		Msg("stopping foreground tmux server")

	signalErr := process.Signal(syscall.SIGTERM)

	timer := time.NewTimer(s.stopGrace)
	defer timer.Stop()

	select {
	case waitErr := <-waited:
		if err := errors.Join(
			normalizeSignalError(signalErr),
			classifyWait(waitErr, true),
		); err != nil {
			return oops.In("daemon").Code("supervisor_failed").With("operation", "stop").Wrap(err)
		}

		return nil
	case <-timer.C:
		zerolog.Ctx(ctx).Warn().Str("component", "daemon").Str("operation", "stop").
			Str("status", "degraded").Str("reason", "stop_grace_exceeded").
			Msg("foreground tmux server requires forced stop")

		killErr := process.Kill()
		waitErr := <-waited

		err := errors.Join(
			normalizeSignalError(signalErr),
			killErr,
			classifyWait(waitErr, true),
			ErrStopIncomplete,
		)

		return oops.In("daemon").Code("supervisor_failed").With("operation", "stop").Wrap(err)
	}
}

func (s *Supervisor) logStarted(ctx context.Context, process foregroundProcess) {
	event := zerolog.Ctx(ctx).Info().
		Str("component", "daemon").
		Str("operation", "start").
		Str("status", "started").
		Int64("stop_grace_ms", s.stopGrace.Milliseconds())

	if s.binary != "" {
		event = event.Str("binary", s.binary)
	}

	if s.socket != "" {
		event = event.Str("socket", s.socket)
	}

	if s.configFile != "" {
		event = event.Str("config_file", s.configFile)
	}

	if command, ok := process.(*commandProcess); ok && command.command.Process != nil {
		event = event.Int("pid", command.command.Process.Pid)
	}

	event.Msg("foreground tmux server started")
}

func classifyWait(err error, stopped bool) error {
	if err == nil || (stopped && isSignalExit(err)) {
		return nil
	}

	return oops.In("daemon").
		Code("supervisor_failed").
		With("operation", "wait").
		Wrap(errors.Join(ErrWait, err))
}

func normalizeSignalError(err error) error {
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}

	return err
}

func isSignalExit(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}

	status, ok := exitErr.Sys().(syscall.WaitStatus)

	return ok && status.Signaled()
}
