//go:build linux || darwin

package session

import (
	"errors"
	"testing"
)

func TestValidateWindowName(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{"main", "api-review", "work 2"} {
		if err := validateWindowName(valid); err != nil {
			t.Fatalf("validateWindowName(%q) = %v, want nil", valid, err)
		}
	}

	for _, invalid := range []string{"", "   ", "bad\nname", "bad\tname", "esc\x1bname"} {
		if err := validateWindowName(invalid); !errors.Is(err, ErrInvalidWindowName) {
			t.Fatalf("validateWindowName(%q) = %v, want ErrInvalidWindowName", invalid, err)
		}
	}
}

func TestPaneActionsRejectMissingServerOrInvalidPane(t *testing.T) {
	t.Parallel()

	workflow := &Workflow{}
	target := Session{ID: "$1", Name: "dev", Kind: KindLive}

	if _, err := workflow.ClosePane(
		t.Context(),
		target,
		"%1",
		false,
	); !errors.Is(
		err,
		errServerRequired,
	) {
		t.Fatalf("ClosePane without server = %v, want errServerRequired", err)
	}

	if _, err := workflow.RenameWindow(
		t.Context(),
		RenameWindowRequest{Session: target, PaneID: "%1", Name: "review"},
	); !errors.Is(
		err,
		errServerRequired,
	) {
		t.Fatalf("RenameWindow without server = %v, want errServerRequired", err)
	}

	if _, err := workflow.RenameWindow(
		t.Context(),
		RenameWindowRequest{Session: target, PaneID: "%1", Name: "   "},
	); !errors.Is(
		err,
		ErrInvalidWindowName,
	) {
		t.Fatalf("RenameWindow empty name = %v, want ErrInvalidWindowName", err)
	}
}
