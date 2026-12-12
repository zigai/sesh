//go:build linux || darwin

package picker

import (
	"errors"
	"io"
	"math"
	"os"

	"github.com/charmbracelet/x/term"
	"golang.org/x/sys/unix"
)

const (
	escByte                  = 0x1b
	escDisambiguateTimeoutMS = 10
	csiUEscape               = "\x1b[27u"
)

var _ term.File = terminalInput{file: nil, beforeWait: nil}

type terminalInput struct {
	file       *os.File
	beforeWait func()
}

func programInput(input io.Reader) io.Reader {
	file, ok := input.(*os.File)
	if !ok || !term.IsTerminal(file.Fd()) {
		return input
	}

	return terminalInput{file: file, beforeWait: nil}
}

func (i terminalInput) Read(data []byte) (int, error) {
	n, err := i.file.Read(data)
	if err != nil || n != 1 || data[0] != escByte || len(data) < len(csiUEscape) {
		return n, err
	}

	if i.beforeWait != nil {
		i.beforeWait()
	}

	// Bubble Tea / ultraviolet waits 50ms on a bare 0x1b byte even when tmux forwards Escape with
	// escape-time 0. Converting an unaccompanied 0x1b to CSI u Escape lets ultraviolet dispatch
	// KeyEscape immediately while preserving any multi-byte or split escape sequence.
	if waitReadable(i.file.Fd(), escDisambiguateTimeoutMS) {
		more, readErr := i.file.Read(data[1:])

		return 1 + more, readErr
	}

	return copy(data, csiUEscape), nil
}

func (i terminalInput) Write(data []byte) (int, error) {
	return i.file.Write(data)
}

func (i terminalInput) Close() error {
	return i.file.Close()
}

func (i terminalInput) Fd() uintptr {
	return i.file.Fd()
}

func (i terminalInput) Name() string {
	return i.file.Name()
}

func waitReadable(fd uintptr, timeoutMS int) bool {
	if fd > math.MaxInt32 {
		return false
	}

	pollFds := []unix.PollFd{{
		Fd:      int32(fd),
		Events:  unix.POLLIN,
		Revents: 0,
	}}

	for {
		ready, err := unix.Poll(pollFds, timeoutMS)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		return err == nil && ready > 0 && pollFds[0].Revents&unix.POLLIN != 0
	}
}
