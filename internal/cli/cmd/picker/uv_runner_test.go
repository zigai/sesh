//go:build linux || darwin

package picker

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/muesli/cancelreader"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/testsupport/ptytest"
	"github.com/zigai/sesh/internal/tui"
)

type uvStubServices struct {
	sessions []session.Session
}

func (c uvStubServices) LoadCatalog(context.Context) (session.CatalogResult, error) {
	return session.CatalogResult{
		Sessions: c.sessions,
		Status:   session.StatusComplete,
		LiveErr:  nil,
		SavedErr: nil,
	}, nil
}

func (uvStubServices) TmuxIsInsideTmux() bool { return true }

func (uvStubServices) EnterSession(context.Context, session.Session) (tui.EnterOutcome, error) {
	return tui.EnterOutcome{}, nil
}

func (uvStubServices) GetWorkingDirectory() (string, error) { return "/tmp", nil }

func (uvStubServices) UpdateModelState(context.Context, session.StateUpdate) error { return nil }

func (uvStubServices) DeferAgentViews([]tui.AgentView) bool { return true }

func (uvStubServices) Accepts(action.Location, action.ID) bool { return false }

func (uvStubServices) Dispatch(context.Context, action.Invocation) (any, error) {
	return struct{}{}, nil
}

func (uvStubServices) TmuxActivatePane(
	context.Context,
	session.Session,
	string,
) error {
	return nil
}

func (uvStubServices) TmuxPaneLocations(
	context.Context,
) ([]tui.PaneLocation, error) {
	return nil, nil
}

func TestUVCommandPanicEndsPopupWithError(t *testing.T) {
	t.Parallel()

	tests := map[string]tea.Cmd{
		"command": func() tea.Msg { panic("command exploded") },
		"batched command": tea.Batch(
			func() tea.Msg { return nil },
			func() tea.Msg { panic("batched command exploded") },
		),
	}

	for name, cmd := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			msgs := make(chan tea.Msg, 1)
			errCh := make(chan error, 1)

			runUVCmd(t.Context(), cmd, msgs, errCh)

			select {
			case err := <-errCh:
				if !panicked(err) {
					t.Fatalf("popup error = %v, want a recovered panic", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("panicking command did not end the popup")
			}
		})
	}
}

func TestUVInputPanicCarryingAShutdownErrorStillEndsThePopupWithError(t *testing.T) {
	t.Parallel()

	for _, value := range []error{io.EOF, cancelreader.ErrCanceled} {
		if err := filterUVInputError(recoveredPanic("read_picker_input", value)); !panicked(err) {
			t.Errorf("input panic with %v = %v, want a recovered panic error", value, err)
		}
	}
}

func TestUVPopupRendersImmediatelyAndClosesQuicklyOnEscape(t *testing.T) {
	t.Parallel()

	master, slave := ptytest.Open(t)

	cfg := config.DefaultConfig()
	state := &session.State{
		Version:          session.CurrentHistoryVersion,
		PopupDisplayMode: "sesh",
	}

	stub := uvStubServices{
		sessions: []session.Session{
			{ID: "$1", Name: "alpha-uv", Kind: session.KindLive, Origin: session.OriginLocal},
			{ID: "$2", Name: "beta-uv", Kind: session.KindLive, Origin: session.OriginLocal},
		},
	}

	model, err := tui.NewPopupModel(t.Context(), cfg, state, tui.Services{
		Catalog:          stub,
		Detector:         stub,
		Enterer:          stub,
		Actions:          stub,
		Panes:            stub,
		WorkingDirectory: stub,
		State:            stub,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer model.Close(t.Context())

	runCtx, cancelRun := context.WithCancel(t.Context())
	done := make(chan error, 1)

	started := time.Now()

	go func() {
		_, runErr := runUVPopup(runCtx, model, uvRunOptions{
			Input:   slave,
			Output:  slave,
			Env:     []string{"TERM=xterm-256color", "COLORTERM=truecolor"},
			Width:   100,
			Height:  30,
			Profile: colorprofile.TrueColor,
			Resizes: nil,
		})
		done <- runErr
	}()

	var (
		outMu  sync.Mutex
		output bytes.Buffer
	)

	rendered := make(chan struct{})
	readerDone := make(chan struct{})

	// Keep draining the PTY master for the full popup lifetime so small PTY
	// buffers (1 KB on macOS) cannot block renderer writes before Esc is read.
	go func() {
		defer close(readerDone)

		buf := make([]byte, 4096)
		signaled := false

		for {
			n, readErr := master.Read(buf)
			if n > 0 {
				outMu.Lock()
				output.Write(buf[:n])
				hasBeta := !signaled && bytes.Contains(output.Bytes(), []byte("beta-uv"))
				outMu.Unlock()

				if hasBeta {
					signaled = true

					close(rendered)
				}
			}

			if readErr != nil {
				return
			}
		}
	}()

	exited := false

	defer func() {
		cancelRun()

		if !exited {
			if err := <-done; err != nil {
				t.Logf("cleanup runUVPopup: %v", err)
			}
		}

		_ = slave.Close()
		_ = master.Close()

		<-readerDone
	}()

	select {
	case <-rendered:
	case <-time.After(2 * time.Second):
		outMu.Lock()
		got := output.String()
		outMu.Unlock()

		t.Fatalf("popup did not render beta-uv; got %q", got)
	}

	renderElapsed := time.Since(started)
	escStarted := time.Now()

	if _, err := master.Write([]byte{escByte}); err != nil {
		t.Fatal(err)
	}

	select {
	case runErr := <-done:
		exited = true

		if runErr != nil {
			t.Fatalf("runUVPopup error: %v", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runUVPopup did not exit after Esc")
	}

	escElapsed := time.Since(escStarted)
	if escElapsed > 40*time.Millisecond {
		t.Fatalf("Esc close took %v (render %v), want fast uv close", escElapsed, renderElapsed)
	}

	t.Logf("uv popup render=%v esc_close=%v", renderElapsed, escElapsed)
}
