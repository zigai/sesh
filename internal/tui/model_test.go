package tui

import (
	"context"
	"errors"
	"testing"

	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/session"
)

func TestInjectedServicesDoNotUseProductionDefaults(t *testing.T) {
	_, err := NewPopupModel(
		context.Background(),
		config.DefaultConfig(),
		&session.State{},
		Services{},
	)
	if !errors.Is(err, errIncompleteServices) {
		t.Fatalf("NewPopupModel() error = %v, want %v", err, errIncompleteServices)
	}
}

func TestModelDetectsPresentationMode(t *testing.T) {
	tests := []struct {
		name   string
		inside bool
		popup  bool
		want   uiMode
	}{
		{name: "standalone outside tmux", inside: false, want: modeFullscreen},
		{name: "inline inside tmux", inside: true, want: modeInline},
		{name: "popup inside tmux", inside: true, popup: true, want: modePopup},
		{
			name:   "popup flag outside tmux stays standalone",
			inside: false,
			popup:  true,
			want:   modeFullscreen,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.popup {
				t.Setenv("TMUX_POPUP", "1")
			}

			deps := Dependencies{TmuxIsInsideTmux: func() bool { return test.inside }}

			model, err := newModelWithDeps(config.DefaultConfig(), &session.State{}, deps)
			if err != nil {
				t.Fatalf("newModelWithDeps() error = %v", err)
			}

			if model.mode != test.want {
				t.Fatalf("model mode = %v, want %v", model.mode, test.want)
			}
		})
	}
}

func TestModelRestoresPersistedDisplayMode(t *testing.T) {
	tests := []struct {
		name      string
		persisted string
		want      displayMode
	}{
		{name: "agents", persisted: string(displayModeAgents), want: displayModeAgents},
		{name: "sesh", persisted: string(displayModeSesh), want: displayModeSesh},
		{name: "empty falls back to first mode", persisted: "", want: displayModeSesh},
		{name: "unknown falls back to first mode", persisted: "diagonal", want: displayModeSesh},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			model, err := newModelWithDeps(
				config.DefaultConfig(),
				&session.State{PopupDisplayMode: test.persisted},
				Dependencies{},
			)
			if err != nil {
				t.Fatalf("newModelWithDeps() error = %v", err)
			}

			if model.displayMode != test.want {
				t.Fatalf("model display mode = %v, want %v", model.displayMode, test.want)
			}
		})
	}
}

func TestModelCloseCancelsOperationContext(t *testing.T) {
	model := newTestModel()

	operationContext := model.operationContext()

	select {
	case <-operationContext.Done():
		t.Fatal("operation context was canceled before Close()")
	default:
	}

	model.Close(t.Context())

	select {
	case <-operationContext.Done():
	default:
		t.Fatal("Close() did not cancel the operation context")
	}

	if !errors.Is(operationContext.Err(), context.Canceled) {
		t.Fatalf("operation context error = %v, want context.Canceled", operationContext.Err())
	}

	model.Close(t.Context())
}

func BenchmarkNewModelWithCompleteDependencies(b *testing.B) {
	cfg := config.DefaultConfig()
	st := testState()
	deps := completeNoopDependencies()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		model, err := newModelWithDeps(cfg, st, deps)
		if err != nil {
			b.Fatalf("newModelWithDeps() returned error: %v", err)
		}

		if model == nil {
			b.Fatal("newModelWithDeps() returned nil")
		}

		model.Close(b.Context())
	}
}

func completeNoopDependencies() Dependencies {
	return Dependencies{}
}
