package action_test

import (
	"reflect"
	"testing"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/session"
)

func TestAgentStopBindsAndAllowsRemoteWithConfirm(t *testing.T) {
	t.Parallel()

	target := session.Session{ID: "$1", Name: "work", Kind: session.KindLive}
	subject := action.Subject{Sessions: []session.Session{target}, Pane: "%12"}

	input, err := action.AgentStop.Bind(subject, nil)
	if err != nil {
		t.Fatal(err)
	}

	if input.Session.ID != "$1" || input.Pane != "%12" {
		t.Fatalf("input = %+v", input)
	}

	encoded, err := action.AgentStop.EncodeInput(input)
	if err != nil {
		t.Fatal(err)
	}

	decoded, err := action.AgentStop.DecodeInput(encoded)
	if err != nil || !reflect.DeepEqual(decoded, input) {
		t.Fatalf("round trip = %+v, %v", decoded, err)
	}

	if _, err := action.AgentStop.DecodeInput([]byte(`{"extra":true}`)); err == nil {
		t.Fatal("accepted unknown payload field")
	}

	policy := action.PolicyFor(nil, action.AgentStop.Describe())
	if !policy.Confirm || !policy.AllowRemote {
		t.Fatalf("policy = %+v, want confirm=true allow_remote=true", policy)
	}

	if _, err := action.AgentStop.Bind(
		action.Subject{Sessions: subject.Sessions},
		nil,
	); err == nil {
		t.Fatal("accepted missing pane")
	}
}

func TestAgentCloseAndRenameWindowAndSessionKillPolicies(t *testing.T) {
	t.Parallel()

	target := session.Session{ID: "$2", Name: "dev", Kind: session.KindLive}
	subject := action.Subject{Sessions: []session.Session{target}, Pane: "%9"}

	closeInput, err := action.AgentClose.Bind(subject, action.Values{"force": {"true"}})
	if err != nil {
		t.Fatal(err)
	}

	if closeInput.Session.ID != "$2" || closeInput.Pane != "%9" || !closeInput.Force {
		t.Fatalf("close input = %+v", closeInput)
	}

	closePolicy := action.PolicyFor(nil, action.AgentClose.Describe())
	if !closePolicy.Confirm || !closePolicy.AllowRemote {
		t.Fatalf("agent.close policy = %+v, want confirm=true allow_remote=true", closePolicy)
	}

	renameInput, err := action.SessionRenameWindow.Bind(subject, action.Values{"name": {"review"}})
	if err != nil {
		t.Fatal(err)
	}

	if renameInput.Session.ID != "$2" || renameInput.Pane != "%9" || renameInput.Name != "review" {
		t.Fatalf("rename input = %+v", renameInput)
	}

	if _, err := action.SessionRenameWindow.Bind(subject, nil); err == nil {
		t.Fatal("accepted missing window name")
	}

	renamePolicy := action.PolicyFor(nil, action.SessionRenameWindow.Describe())
	if renamePolicy.Confirm || !renamePolicy.AllowRemote {
		t.Fatalf(
			"session.rename-window policy = %+v, want confirm=false allow_remote=true",
			renamePolicy,
		)
	}

	killPolicy := action.PolicyFor(nil, action.SessionKill.Describe())
	if !killPolicy.Confirm || !killPolicy.AllowRemote {
		t.Fatalf("session.kill policy = %+v, want confirm=true allow_remote=true", killPolicy)
	}

	deletePolicy := action.PolicyFor(nil, action.SessionDelete.Describe())
	if !deletePolicy.Confirm || deletePolicy.AllowRemote {
		t.Fatalf("session.delete policy = %+v, want confirm=true allow_remote=false", deletePolicy)
	}
}
