//go:build linux || darwin

package picker

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/charmbracelet/colorprofile"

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

	done := make(chan error, 1)

	started := time.Now()

	go func() {
		_, runErr := runUVPopup(t.Context(), model, uvRunOptions{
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

	var output bytes.Buffer

	buf := make([]byte, 4096)
	deadline := time.Now().Add(2 * time.Second)
	rendered := false

	for time.Now().Before(deadline) {
		_ = master.SetReadDeadline(time.Now().Add(20 * time.Millisecond))

		n, _ := master.Read(buf)
		if n > 0 {
			output.Write(buf[:n])

			if bytes.Contains(output.Bytes(), []byte("beta-uv")) {
				rendered = true

				break
			}
		}
	}

	renderElapsed := time.Since(started)

	if !rendered {
		t.Fatalf("popup did not render beta-uv; got %q", output.String())
	}

	escStarted := time.Now()

	if _, err := master.Write([]byte{escByte}); err != nil {
		t.Fatal(err)
	}

	select {
	case runErr := <-done:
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
