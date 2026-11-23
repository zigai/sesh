package actioncli

import (
	"os"
	"testing"

	"github.com/zigai/sesh/internal/action"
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
