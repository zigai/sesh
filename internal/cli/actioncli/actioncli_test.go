package actioncli

import (
	"context"
	"os"
	"testing"

	"github.com/spf13/cobra"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/testsupport/testenv"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.RunIsolated(m))
}

func TestRemoteTaskSubjectBindsTaskSelector(t *testing.T) {
	subject := action.Subject{At: action.Peer("prod"), Sessions: nil, Pane: "", Task: ""}
	if err := resolvePeerSubject(&subject, nil, action.SubjectTask, []string{"t1"}); err != nil {
		t.Fatalf("resolvePeerSubject(SubjectTask, [t1]) = %v", err)
	}

	input, err := action.TaskSleep.Bind(subject, nil)
	if err != nil {
		t.Fatalf("TaskSleep.Bind() = %v", err)
	}

	if input.Task != "t1" {
		t.Fatalf("TaskSleep.Bind() = %+v, want task t1", input)
	}
}

func TestDispatchRejectsClientSessionWithoutClient(t *testing.T) {
	cmd := &cobra.Command{}
	addCallerFlags(cmd)

	if err := cmd.Flags().Set(ClientSessionFlag, "$1"); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()

	_, _, err := dispatch(
		context.Background(),
		cmd,
		cfg,
		action.SessionSwitch,
		Options[action.SwitchSession, action.SwitchedSession]{},
		[]string{"work"},
		action.Values{},
	)
	if action.CodeOf(err) != action.CodeInvalidArgument {
		t.Fatalf("dispatch(--client-session without --client) code = %q, err = %v",
			action.CodeOf(err), err)
	}
}
