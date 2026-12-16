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

	if _, err := workflow.ClosePaneTarget(
		t.Context(),
		target,
		"%1",
		false,
	); !errors.Is(
		err,
		errServerRequired,
	) {
		t.Fatalf("ClosePaneTarget without server = %v, want errServerRequired", err)
	}

	if _, err := workflow.RenameWindowTarget(
		t.Context(),
		target,
		"%1",
		"review",
	); !errors.Is(
		err,
		errServerRequired,
	) {
		t.Fatalf("RenameWindowTarget without server = %v, want errServerRequired", err)
	}

	if _, err := workflow.RenameWindowTarget(
		t.Context(),
		target,
		"%1",
		"   ",
	); !errors.Is(
		err,
		ErrInvalidWindowName,
	) {
		t.Fatalf("RenameWindowTarget empty name = %v, want ErrInvalidWindowName", err)
	}
}
