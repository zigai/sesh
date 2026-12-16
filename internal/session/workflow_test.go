package session_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/session"
)

func TestWorkflow_EnterActionNames(t *testing.T) {
	t.Parallel()

	tests := map[session.EnterAction]string{
		session.EnterNone:        "none",
		session.EnterSwitch:      "switch",
		session.EnterAttach:      "attach",
		session.EnterAction(200): "unknown",
	}

	for action, want := range tests {
		if got := action.String(); got != want {
			t.Errorf("EnterAction(%d).String() = %q, want %q", action, got, want)
		}
	}
}

func TestWorkflow_CreateValidation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	wf := session.NewWorkflow(session.WorkflowOptions{})

	invalid := []string{
		"",
		"has:colon",
		"has.period",
		`back\slash`,
		"tab\there",
		"line\nbreak",
		"esc\x1b",
		"del\x7f",
		"bad\xffutf8",
		"$1",
		"$042",
	}
	for _, name := range invalid {
		if _, err := wf.Create(
			ctx,
			name,
			"/tmp",
		); !errors.Is(
			err,
			session.ErrInvalidSessionName,
		) {
			t.Fatalf("Create(%q) error = %v, want ErrInvalidSessionName", name, err)
		}
	}

	for _, name := range []string{"$", "$a1", "a$1", "$1a", "émoji"} {
		if _, err := wf.Create(
			ctx,
			name,
			"/tmp",
		); errors.Is(
			err,
			session.ErrInvalidSessionName,
		) {
			t.Fatalf("Create(%q) error = %v, want the name accepted", name, err)
		}
	}
}

func TestWorkflow_RenameValidation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	wf := session.NewWorkflow(session.WorkflowOptions{})

	for _, name := range []string{"", "invalid:name", "$3", "line\nbreak"} {
		if _, err := wf.Rename(
			ctx,
			session.RenameRequest{Session: session.NamedSession{Name: "old"}, NewName: name},
		); !errors.Is(
			err,
			session.ErrInvalidSessionName,
		) {
			t.Fatalf("Rename(%q) error = %v, want ErrInvalidSessionName", name, err)
		}
	}
}

func TestWorkflow_EnterValidation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	wf := session.NewWorkflow(session.WorkflowOptions{})

	if _, err := wf.EnterOrCreate(
		ctx,
		"has:colon",
		"/tmp",
	); !errors.Is(
		err,
		session.ErrInvalidSessionName,
	) {
		t.Fatalf("EnterOrCreate error = %v, want ErrInvalidSessionName", err)
	}
}

func TestWorkflow_RequiresEndpointBeforeTmuxWork(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	wf := session.NewWorkflow(session.WorkflowOptions{})

	operations := map[string]func() error{
		"create": func() error {
			_, err := wf.Create(ctx, "dev", "/tmp")

			return wrapWorkflowCall("create", err)
		},
		"enter": func() error {
			_, err := wf.EnterOrCreate(ctx, "dev", "/tmp")

			return wrapWorkflowCall("enter", err)
		},
		"switch": func() error {
			_, err := wf.Switch(ctx, session.SwitchRequest{Name: "dev"})

			return wrapWorkflowCall("switch", err)
		},
		"attach": func() error {
			_, err := wf.Attach(ctx, "dev")

			return wrapWorkflowCall("attach", err)
		},
		"rename": func() error {
			_, err := wf.Rename(ctx, session.RenameRequest{
				Session: session.NamedSession{Name: "dev"},
				NewName: "renamed",
			})

			return wrapWorkflowCall("rename", err)
		},
		"kill": func() error {
			return wrapWorkflowCall(
				"kill",
				wf.Kill(ctx, session.KillRequest{Session: session.NamedSession{Name: "dev"}}),
			)
		},
		"delete": func() error {
			_, err := wf.Delete(
				ctx,
				nil,
				session.DeleteRequest{Session: session.NamedSession{Name: "dev"}},
			)

			return wrapWorkflowCall("delete", err)
		},
	}

	for name, operation := range operations {
		err := operation()
		if err == nil {
			t.Fatalf("%s succeeded without a tmux endpoint", name)
		}

		if code := workflowErrorCode(err); code != "endpoint_required" {
			t.Fatalf("%s error code = %q, want endpoint_required", name, code)
		}
	}
}

func TestWorkflow_SwitchRefusesIncompleteRequestsBeforeTmuxWork(t *testing.T) {
	t.Parallel()

	wf := session.NewWorkflow(session.WorkflowOptions{})
	target := &session.Session{
		ID:     "$1",
		Name:   "dev",
		Kind:   session.KindLive,
		Origin: session.OriginLocal,
	}
	client := &session.InvokingClient{Name: "/dev/pts/1", OriginSessionID: "$0"}

	tests := map[string]struct {
		req  session.SwitchRequest
		want error
	}{
		"client without origin": {
			req: session.SwitchRequest{
				Name:   "dev",
				Client: &session.InvokingClient{Name: "/dev/pts/1"},
			},
			want: session.ErrInvokingClientUnavailable,
		},
		"origin without client": {
			req: session.SwitchRequest{
				Target: target,
				Client: &session.InvokingClient{OriginSessionID: "$0"},
			},
			want: session.ErrInvokingClientUnavailable,
		},
		"target without client": {
			req:  session.SwitchRequest{Target: target},
			want: session.ErrInvokingClientUnavailable,
		},
		"neither name nor target": {
			req:  session.SwitchRequest{Client: client},
			want: gotmux.ErrInvalidArgument,
		},
		"name and target": {
			req:  session.SwitchRequest{Name: "dev", Target: target, Client: client},
			want: gotmux.ErrInvalidArgument,
		},
	}

	for name, test := range tests {
		_, err := wf.Switch(t.Context(), test.req)
		if !errors.Is(err, test.want) {
			t.Fatalf("%s: Switch error = %v, want %v", name, err, test.want)
		}
	}
}

func wrapWorkflowCall(operation string, err error) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("%s: %w", operation, err)
}

func workflowErrorCode(err error) string {
	structured, ok := oops.AsOops(err)
	if !ok {
		return ""
	}

	code, _ := structured.Code().(string)

	return code
}
