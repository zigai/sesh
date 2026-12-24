package action

import (
	"fmt"
	"strconv"
)

var (
	TaskMenu = define(Descriptor{
		ID:      "task.menu",
		Title:   "New task menu",
		Summary: "Show the popup that starts a task or opens a tab",
		Help: "Show a popup on the invoking client that starts a task.\n\n" +
			"In a project session or a repository it picks whether the task works in a new worktree or " +
			"the pane's checkout, or any other checkout or branch from the expanded list, and which agent " +
			"runs there. Elsewhere it offers a plain tab or a loose task in the pane's directory.",
		Subject:     SubjectNone,
		Arity:       ArityOne,
		Params:      nil,
		NeedsClient: true,
		Interactive: true,
		Destructive: false,
		Remote:      RemoteAccessNever,
		InPicker:    false,
		check:       nil,
	},
		func(Subject, Values) (OpenTaskMenu, error) { return OpenTaskMenu{}, nil },
		func(OpenedTaskMenu) string { return "" },
	)

	TaskNew = define(Descriptor{
		ID:      "task.new",
		Title:   "New task",
		Summary: "Start a task with an agent harness",
		Help: "Start a task window from the invoking pane with the agent harness and configured panes.\n\n" +
			"Inside a project or repository, --where chooses the git checkout (new worktree, existing branch, " +
			"existing worktree, or main checkout); sesh removes only a worktree and branch it created on finish. " +
			"Outside a project, the task runs in the pane's directory. Without an invoking pane, specify --project.",
		Subject: SubjectNone,
		Arity:   ArityOne,
		Params: []Param{
			newParam(
				"harness",
				ParamText,
				"Harness to start the task with",
			).required().
				positional(),
			newParam(
				"where",
				ParamChoice,
				"Checkout a project task works in",
			).withChoices("new", "branch", "worktree", "main").
				withDefault("new"),
			newParam("branch", ParamText, "Branch for --where branch, or the base for --where new"),
			newParam(
				"remote",
				ParamText,
				"Remote that has the --where branch when no local branch does",
			),
			newParam("dir", ParamPath, "Existing worktree for --where worktree"),
			newParam("title", ParamText, "What the task is about"),
			newParam("project", ParamPath, "Project to start the task in instead of the pane's"),
			newParam("layout", ParamText, "Named task layout for the window"),
		},
		NeedsClient: true,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessOnByDefault,
		InPicker:    false,
		check:       nil,
	}, func(_ Subject, values Values) (NewTask, error) {
		if err := checkNewTask(values); err != nil {
			return NewTask{}, err
		}

		return NewTask{
			Harness: values.String(
				"harness",
			),
			Where:  values.String("where"),
			Branch: values.String("branch"),
			Remote: values.String(
				"remote",
			),
			Directory: values.String("dir"),
			Title:     values.String("title"),
			Project:   values.String("project"),
			Layout:    values.String("layout"),
		}, nil
	}, func(out StartedTask) string {
		if out.Number == 0 {
			return "Started task " + out.ID
		}

		return "Started task " + strconv.Itoa(out.Number)
	})

	TaskOffer = define(Descriptor{
		ID:      "task.offer",
		Title:   "Task choices",
		Summary: "List what a new task can start with in a project",
		Help: "List the agents and checkouts a new task can start with in the named git project, " +
			"found by its directory name among the configured projects. With --describe the branches are " +
			"described too. The new task popup uses it to start a task on a remote connection.",
		Subject: SubjectNone,
		Arity:   ArityOne,
		Params: []Param{
			newParam("project", ParamText, "Name of the project").required().positional(),
			newParam("describe", ParamBool, "Describe the branches"),
		},
		NeedsClient: false,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessOnByDefault,
		InPicker:    false,
		check:       nil,
	}, func(_ Subject, values Values) (OfferTask, error) {
		return OfferTask{Project: values.String("project"), Describe: values.Bool("describe")}, nil
	}, func(out TaskOffered) string { return out.Project })

	TaskTab = define(Descriptor{
		ID:          "task.tab",
		Title:       "New tab",
		Summary:     "Open a plain window in the pane's directory",
		Help:        "Open a plain window next to the current one, in the invoking pane's directory.",
		Subject:     SubjectNone,
		Arity:       ArityOne,
		Params:      nil,
		NeedsClient: true,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessNever,
		InPicker:    false,
		check:       nil,
	}, func(Subject, Values) (OpenTab, error) { return OpenTab{}, nil }, func(OpenedTab) string { return "" })

	TaskPopup = define(Descriptor{
		ID:      "task.popup",
		Title:   "Popup terminal",
		Summary: "Toggle the task's or directory's persistent popup terminal",
		Help: "Open the persistent popup terminal for the invoking task window, or for the invoking " +
			"pane's directory outside a task window. The popup keeps running after it is closed.",
		Subject:     SubjectNone,
		Arity:       ArityOne,
		Params:      nil,
		NeedsClient: true,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessNever,
		InPicker:    false,
		check:       nil,
	},
		func(Subject, Values) (OpenTaskPopup, error) { return OpenTaskPopup{}, nil },
		func(ToggledTaskPopup) string { return "" },
	)

	TaskRelayout = define(Descriptor{
		ID:      "task.relayout",
		Title:   "Relayout task window",
		Summary: "Lay the task window out again for its current size",
		Help: "Lay out the task window of the invoking pane again with --layout, or the first configured " +
			"layout that fits the window's current size. Panes the layout places that the window lacks are " +
			"opened again.",
		Subject:     SubjectNone,
		Arity:       ArityOne,
		Params:      []Param{newParam("layout", ParamText, "Named task layout to apply")},
		NeedsClient: true,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessNever,
		InPicker:    false,
		check:       nil,
	}, func(_ Subject, values Values) (RelayoutTask, error) {
		return RelayoutTask{Layout: values.String("layout")}, nil
	}, func(RelaidOutTask) string { return "" })

	TaskSleep = define(Descriptor{
		ID:      "task.sleep",
		Title:   "Sleep task",
		Summary: "Stop a task's idle agent so it can be resumed later",
		Help: "Stop the agent of a task, keeping its window, editor and popup. " +
			"Only an idle agent whose harness has a verified stop and whose native resume command AHT holds " +
			"can sleep. Its pane shows a placeholder until the task is woken.",
		Subject:     SubjectTask,
		Arity:       ArityOne,
		Params:      nil,
		NeedsClient: false,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessOnByDefault,
		InPicker:    false,
		check:       nil,
	}, func(subject Subject, _ Values) (SleepTask, error) {
		return SleepTask{Task: subject.Task}, nil
	}, func(out SleptTask) string { return "Task " + out.ID + " is asleep" })

	TaskWake = define(Descriptor{
		ID:      "task.wake",
		Title:   "Wake task",
		Summary: "Resume a sleeping task's agent",
		Help: "Relaunch the agent of a sleeping task in its pane through the harness's native resume. " +
			"The relaunch is reported once it is dispatched; whether the conversation resumed is up to the harness.",
		Subject:     SubjectTask,
		Arity:       ArityOne,
		Params:      nil,
		NeedsClient: false,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessOnByDefault,
		InPicker:    false,
		check:       nil,
	}, func(subject Subject, _ Values) (WakeTask, error) {
		return WakeTask{Task: subject.Task}, nil
	}, func(out WokenTask) string {
		if out.AlreadyAwake {
			return "Task " + out.ID + " was already awake"
		}

		return "Resumed task " + out.ID
	})

	TaskOpen = define(Descriptor{
		ID:      "task.open",
		Title:   "Open task window",
		Summary: "Open again the window of a task that has none",
		Help: "Open the window of a task whose window was closed or lost, with its project's panes and layout: " +
			"a project task's in its project session, a loose task's next to the invoking window. A sleeping " +
			"task's agent resumes through its native resume command; any other task starts a new agent.",
		Subject:     SubjectTask,
		Arity:       ArityOne,
		Params:      nil,
		NeedsClient: false,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessNever,
		InPicker:    false,
		check:       nil,
	}, func(subject Subject, _ Values) (OpenTask, error) {
		return OpenTask{Task: subject.Task}, nil
	}, func(out OpenedTask) string { return "Opened task " + out.ID })

	TaskFinish = define(Descriptor{
		ID:      "task.finish",
		Title:   "Finish task",
		Summary: "Remove a task's window, popup, worktree and branch",
		Help: "Remove a task: its popup terminal, its window, and for a project task its worktree and branch. " +
			"Without discard it refuses when that would lose work: commits not merged into the base branch, " +
			"uncommitted changes, or a pull request closed without merging. The project's finish command runs in its " +
			"worktree first unless --skip-run; a failing command stops the finish.",
		Subject: SubjectTask,
		Arity:   ArityOne,
		Params: []Param{
			newParam("discard", ParamBool, "Remove the task even if that loses work"),
			newParam("skip-run", ParamBool, "Leave out the project's finish command"),
		},
		NeedsClient: false,
		Interactive: false,
		Destructive: true,
		Remote:      RemoteAccessOffByDefault,
		InPicker:    false,
		check:       nil,
	}, func(subject Subject, values Values) (FinishTask, error) {
		return FinishTask{
			Task:    subject.Task,
			Discard: values.Bool("discard"),
			SkipRun: values.Bool("skip-run"),
		}, nil
	}, func(out FinishedTask) string { return "Finished task " + out.ID })

	TaskMerge = define(Descriptor{
		ID:      "task.merge",
		Title:   "Merge task",
		Summary: "Rebase a task's branch onto its base, push it there, and finish the task",
		Help: "Put a task's branch on its base branch without a merge commit, in a window of the task's popup " +
			"terminal: refuse with uncommitted changes, fetch, rebase onto origin's base (a conflict aborts the " +
			"rebase and leaves the branch as it was), run the project's merge check, push to origin's base as a " +
			"fast-forward, fast-forward the main checkout's base when it is clean, and then finish the task.",
		Subject:     SubjectTask,
		Arity:       ArityOne,
		Params:      nil,
		NeedsClient: false,
		Interactive: false,
		Destructive: true,
		Remote:      RemoteAccessOffByDefault,
		InPicker:    false,
		check:       nil,
	}, func(subject Subject, _ Values) (MergeTask, error) {
		return MergeTask{Task: subject.Task}, nil
	}, func(out StartedTaskMerge) string { return "Merging task " + out.ID })

	TaskRun = define(Descriptor{
		ID:      "task.run",
		Title:   "Run task action",
		Summary: "Run a named task action in the task's popup terminal",
		Help: "Run one of the configured task actions headless in the task's worktree, in a new window of " +
			"the task's popup terminal named after the action. The window stays open after the run.",
		Subject: SubjectTask,
		Arity:   ArityOne,
		Params: []Param{
			newParam("action", ParamText, "Task action to run").required().positional(),
		},
		NeedsClient: false,
		Interactive: false,
		Destructive: false,
		Remote:      RemoteAccessOnByDefault,
		InPicker:    false,
		check:       nil,
	}, func(subject Subject, values Values) (RunTaskAction, error) {
		return RunTaskAction{Task: subject.Task, Action: values.String("action")}, nil
	}, func(out StartedTaskAction) string { return "Started " + out.Action + " for task " + out.ID })
)

type OpenTaskMenu struct{}

type OpenedTaskMenu struct{}

type NewTask struct {
	Harness   string `json:"harness"`
	Where     string `json:"where"`
	Branch    string `json:"branch"`
	Remote    string `json:"remote"`
	Directory string `json:"directory"`
	Title     string `json:"title"`
	Project   string `json:"project"`
	Layout    string `json:"layout"`
}

type StartedTask struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Number    int    `json:"number"`
	Directory string `json:"directory"`
	Branch    string `json:"branch"`
	Session   string `json:"session"`
}

type OfferTask struct {
	Project  string `json:"project"`
	Describe bool   `json:"describe"`
}

type TaskOffered struct {
	Project    string                `json:"project"`
	Harnesses  []string              `json:"harnesses"`
	Locations  []OfferedLocation     `json:"locations"`
	Current    int                   `json:"current"`
	NextNumber int                   `json:"nextNumber"`
	Branches   []string              `json:"branches"`
	Refs       map[string]OfferedRef `json:"refs"`
	Starts     map[string]string     `json:"starts"`
}

type OfferedLocation struct {
	Where     string `json:"where"`
	Branch    string `json:"branch"`
	Remote    string `json:"remote"`
	Directory string `json:"directory"`
	Task      string `json:"task"`
	TaskTitle string `json:"taskTitle"`
}

type OfferedRef struct {
	TimeUnix    int64  `json:"time"`
	Subject string `json:"subject"`
	Ahead   int    `json:"ahead"`
	Behind  int    `json:"behind"`
}

type OpenTab struct{}

type OpenedTab struct{}

type OpenTaskPopup struct{}

type ToggledTaskPopup struct {
	Task string `json:"task"`
}

type RelayoutTask struct {
	Layout string `json:"layout"`
}

type RelaidOutTask struct {
	Task string `json:"task"`
}

type SleepTask struct {
	Task string `json:"task"`
}

type SleptTask struct {
	ID string `json:"id"`
}

type WakeTask struct {
	Task string `json:"task"`
}

type WokenTask struct {
	ID           string `json:"id"`
	AlreadyAwake bool   `json:"alreadyAwake"`
}

type OpenTask struct {
	Task string `json:"task"`
}

type OpenedTask struct {
	ID string `json:"id"`
}

type FinishTask struct {
	Task    string `json:"task"`
	Discard bool   `json:"discard"`
	SkipRun bool   `json:"skipRun"`
}

type FinishedTask struct {
	ID string `json:"id"`
}

type MergeTask struct {
	Task string `json:"task"`
}

type StartedTaskMerge struct {
	ID string `json:"id"`
}

type RunTaskAction struct {
	Task   string `json:"task"`
	Action string `json:"action"`
}

type StartedTaskAction struct {
	ID     string `json:"id"`
	Action string `json:"action"`
}

func checkNewTask(values Values) error {
	where := values.String("where")
	if where == "worktree" && values.String("dir") == "" {
		return Wrap(
			CodeInvalidArgument,
			fmt.Errorf("%w: --where worktree requires --dir", ErrInvalidParam),
		)
	}

	if where == "branch" && values.String("branch") == "" {
		return Wrap(
			CodeInvalidArgument,
			fmt.Errorf("%w: --where branch requires --branch", ErrInvalidParam),
		)
	}

	return nil
}
