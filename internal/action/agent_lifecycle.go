package action

import "fmt"

var (
	AgentStop = define(Descriptor{
		ID:      "agent.stop",
		Title:   "Stop agent",
		Summary: "Gracefully stop the coding agent running in a pane",
		Help: "Send the harness's graceful exit sequence to the agent pane and verify its foreground " +
			"process exits, leaving the pane and shell open.",
		Subject:     SubjectAgentPane,
		Arity:       ArityOne,
		Params:      nil,
		NeedsClient: false,
		Interactive: false,
		Destructive: true,
		Remote:      RemoteAccessOnByDefault,
		InPicker:    false,
		check:       nil,
	}, func(subject Subject, _ Values) (StopAgent, error) {
		return StopAgent{Session: RefOf(subject.Sessions[0]), Pane: subject.Pane}, nil
	}, func(out StoppedAgent) string {
		if !out.Stopped {
			return "No running agent in " + out.Pane
		}

		if out.Harness != "" {
			return fmt.Sprintf("Stopped %s in %s", out.Harness, out.Pane)
		}

		return "Stopped agent in " + out.Pane
	})

	AgentClose = define(Descriptor{
		ID:      "agent.close",
		Title:   "Close pane",
		Summary: "Stop the agent if running and close its tmux pane",
		Help: "Gracefully stop any coding agent running in the selected pane, then close the pane. " +
			"Closes the window when it is the last pane; refuses the last pane of an attached session " +
			"unless --force is given.",
		Subject: SubjectAgentPane,
		Arity:   ArityOne,
		Params: []Param{
			forceParam("Close even if the agent resists or the session is attached"),
		},
		NeedsClient: false,
		Interactive: false,
		Destructive: true,
		Remote:      RemoteAccessOnByDefault,
		InPicker:    false,
		check:       nil,
	}, func(subject Subject, values Values) (CloseAgent, error) {
		return CloseAgent{
			Session: RefOf(subject.Sessions[0]),
			Pane:    subject.Pane,
			Force:   values.Bool("force"),
		}, nil
	}, func(out ClosedAgent) string {
		return "Closed pane " + out.Pane
	})

	SessionRenameWindow = define(Descriptor{
		ID:      "session.rename-window",
		Title:   "Rename window",
		Summary: "Rename the tmux window containing an agent pane",
		Help:    "Rename the selected agent pane's tmux window.",
		Subject: SubjectAgentPane,
		Arity:   ArityOne,
		Params: []Param{
			newParam("name", ParamText, "New window name").required().positional(),
		},
		NeedsClient: false,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessOnByDefault,
		InPicker:    false,
		check:       nil,
	}, func(subject Subject, values Values) (RenameWindow, error) {
		return RenameWindow{
			Session: RefOf(subject.Sessions[0]),
			Pane:    subject.Pane,
			Name:    values.String("name"),
		}, nil
	}, func(out RenamedWindow) string {
		return fmt.Sprintf("Renamed window %s to %s", out.PreviousName, out.Name)
	})
)

type StopAgent struct {
	Session SessionRef `json:"session"`
	Pane    string     `json:"pane"`
}

type StoppedAgent struct {
	Session SessionRef `json:"session"`
	Pane    string     `json:"pane"`
	Harness string     `json:"harness,omitempty"`
	Stopped bool       `json:"stopped"`
}

type CloseAgent struct {
	Session SessionRef `json:"session"`
	Pane    string     `json:"pane"`
	Force   bool       `json:"force"`
}

type ClosedAgent struct {
	Session SessionRef `json:"session"`
	Pane    string     `json:"pane"`
	Window  string     `json:"window"`
	Closed  bool       `json:"closed"`
}

type RenameWindow struct {
	Session SessionRef `json:"session"`
	Pane    string     `json:"pane"`
	Name    string     `json:"name"`
}

type RenamedWindow struct {
	Session      SessionRef `json:"session"`
	Window       string     `json:"window"`
	PreviousName string     `json:"previousName"`
	Name         string     `json:"name"`
}
