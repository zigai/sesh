//go:build linux || darwin

package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/pickeripc"
	"github.com/zigai/sesh/internal/project"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/setup"
	"github.com/zigai/sesh/internal/task"
)

const (
	paneEnvironment      = "TMUX_PANE"
	popupWidthShare      = 85
	popupHeightShare     = 80
	popupPercentBase     = 100
	popupBorderCells     = 2
	defaultPopupExecCols = 80
	defaultPopupExecRows = 24
	popupExecVerb        = "popup-exec"
	popupDetachKey       = "C-p"
)

var (
	ErrNotInTask        = errors.New("the invoking window is not a task window")
	ErrLedgerRequired   = errors.New("task ledger is not configured")
	ErrProjectNotHere   = errors.New("no git project has that name on this machine")
	ErrProjectAmbiguous = errors.New("several git projects have that name on this machine")
)

type TaskOffer struct {
	Project string
	Offer   task.Offer
}

type TaskPopupExecRequest struct {
	OuterSocket  string
	OuterClient  string
	OuterSession string
	OuterWindow  string
	OuterDir     string
	OuterTerm    string
	OuterTask    string
	PopupTTY     string
	TmuxEnv      string
	ClientEnv    []string
	Width        int
	Height       int
	//exhaustruct:optional
	ExistingServerOnly bool
}

type TaskPopupExecPlan struct {
	Argv        []string
	Env         []string
	SessionName string
}

func (local *Local) registerTaskHandlers() {
	handle(local, action.TaskNew, local.startTask)
	handle(local, action.TaskOffer, local.offerTask)
	handle(local, action.TaskTab, local.openTab)
	handle(local, action.TaskPopup, local.openTaskPopup)
	handle(local, action.TaskRelayout, local.relayoutTask)
	handle(local, action.TaskSleep, local.sleepTask)
	handle(local, action.TaskWake, local.wakeTask)
	handle(local, action.TaskOpen, local.openTask)
	handle(local, action.TaskFinish, local.finishTask)
	handle(local, action.TaskRun, local.runTaskAction)
	handle(local, action.TaskMerge, local.mergeTask)
}

func (local *Local) TaskOffer(
	ctx context.Context,
	caller action.Caller,
	dir string,
	describe bool,
) (TaskOffer, error) {
	offered := TaskOffer{Project: "", Offer: task.Offer{
		Harnesses:  nil,
		Project:    "",
		Locations:  nil,
		Current:    -1,
		NextNumber: 0,
		Branches:   nil,
		Refs:       nil,
		Starts:     nil,
	}}

	service, place, err := local.taskPlace(ctx, caller)
	if err != nil {
		return offered, err
	}

	if dir != "" {
		if place, err = local.projectOf(ctx, place, dir); err != nil {
			return offered, err
		}
	}

	offered.Offer, err = service.Offer(ctx, place, describe)
	if err != nil {
		return offered, oops.In("app").With("operation", "offer_task").Wrap(err)
	}

	if offered.Offer.Project != "" {
		offered.Project = filepath.Base(offered.Offer.Project)
	}

	return offered, nil
}

func (local *Local) ShowTask(ctx context.Context, caller action.Caller, id string) error {
	if local.taskLedger == "" {
		return action.Wrap(action.CodeUnavailable, ErrLedgerRequired)
	}

	navigator, err := local.navigator(caller)
	if err != nil {
		return err
	}

	tasks, err := task.Inventory(ctx, local.server, task.NewStore(local.taskLedger))
	if err != nil {
		return oops.In("app").With("operation", "show_task").Wrap(err)
	}

	index := slices.IndexFunc(tasks, func(live task.Live) bool { return live.Record.ID == id })
	if index < 0 {
		return oops.In("app").With("operation", "show_task").Wrap(task.ErrNotFound)
	}

	live := tasks[index]
	if !live.Present {
		if live, err = local.reopenTask(ctx, caller, live.Record); err != nil {
			return err
		}
	}

	if _, err := navigator.Focus(ctx, agents.FocusTarget{
		PaneID: string(
			live.AgentPane,
		),
		SessionID:   string(live.SessionID),
		SessionName: live.SessionName,
	}); err != nil {
		return oops.In("app").With("operation", "show_task").Wrap(err)
	}

	return nil
}

func (local *Local) openTask(
	ctx context.Context,
	caller action.Caller,
	input action.OpenTask,
) (action.OpenedTask, error) {
	if local.taskLedger == "" {
		return action.OpenedTask{ID: input.Task}, action.Wrap(
			action.CodeUnavailable,
			ErrLedgerRequired,
		)
	}

	tasks, err := task.Inventory(ctx, local.server, task.NewStore(local.taskLedger))
	if err != nil {
		return action.OpenedTask{
			ID: input.Task,
		}, oops.In("app").
			With("operation", "open_task").
			Wrap(err)
	}

	index := slices.IndexFunc(
		tasks,
		func(live task.Live) bool { return live.Record.ID == input.Task },
	)
	if index < 0 {
		return action.OpenedTask{
			ID: input.Task,
		}, oops.In("app").
			With("operation", "open_task").
			Wrap(task.ErrNotFound)
	}

	if !tasks[index].Present {
		_, err = local.reopenTask(ctx, caller, tasks[index].Record)
	}

	return action.OpenedTask{ID: input.Task}, err
}

func (local *Local) reopenTask(
	ctx context.Context,
	caller action.Caller,
	record task.Record,
) (task.Live, error) {
	service, err := local.taskService()
	if err != nil {
		return task.Live{}, err
	}

	place, err := local.reopenPlace(ctx, caller, record)
	if err != nil {
		return task.Live{}, err
	}

	if _, err := service.Reopen(ctx, place, record.ID); err != nil {
		return task.Live{}, oops.In("app").With("operation", "open_task").Wrap(err)
	}

	tasks, err := task.Inventory(ctx, local.server, task.NewStore(local.taskLedger))
	if err != nil {
		return task.Live{}, oops.In("app").With("operation", "open_task").Wrap(err)
	}

	index := slices.IndexFunc(
		tasks,
		func(live task.Live) bool { return live.Record.ID == record.ID && live.Present },
	)
	if index < 0 {
		return task.Live{}, oops.In("app").With("operation", "open_task").Wrap(task.ErrNotFound)
	}

	return tasks[index], nil
}

func (local *Local) reopenPlace(
	ctx context.Context,
	caller action.Caller,
	record task.Record,
) (task.Place, error) {
	if record.Kind == task.KindLoose {
		_, place, err := local.taskPlace(ctx, caller)

		return place, err
	}

	return local.projectPlace(
		ctx,
		task.Place{
			Pane:    gotmux.PaneID(cmp.Or(caller.Pane, os.Getenv(paneEnvironment))),
			Session: "",
			Dir:     "",
			Project: "",
			Task:    "",
		},
		record.Project,
	)
}

func (local *Local) startTask(
	ctx context.Context,
	caller action.Caller,
	input action.NewTask,
) (action.StartedTask, error) {
	none := action.StartedTask{ID: "", Kind: "", Number: 0, Directory: "", Branch: "", Session: ""}

	request := task.Request{
		Harness: input.Harness,
		Title:   strings.TrimSpace(input.Title),
		Location: task.Location{
			Where:     task.Where(input.Where),
			Branch:    input.Branch,
			Remote:    input.Remote,
			Directory: input.Directory,
			Task:      "",
			TaskTitle: "",
		},
		Layout: input.Layout,
	}

	service, place, err := local.startPlace(ctx, caller, input.Project, request)
	if err != nil {
		return none, err
	}

	record, err := service.Start(ctx, place, request)
	started := action.StartedTask{
		ID:        record.ID,
		Kind:      string(record.Kind),
		Number:    record.Number,
		Directory: record.Directory,
		Branch:    record.Branch,
		Session:   string(place.Session),
	}

	if err != nil {
		return started, oops.In("app").With("operation", "start_task").Wrap(err)
	}

	return started, nil
}

func (local *Local) startPlace(
	ctx context.Context,
	caller action.Caller,
	dir string,
	request task.Request,
) (*task.Service, task.Place, error) {
	if dir == "" || caller.Pane != "" || os.Getenv(paneEnvironment) != "" {
		service, place, err := local.taskPlace(ctx, caller)
		if err != nil {
			return service, place, err
		}

		if dir == "" {
			if err := service.ValidateStart(place.Project, request); err != nil {
				return service, place, oops.In("app").With("operation", "start_task").Wrap(err)
			}

			return service, place, nil
		}

		return local.validatedProjectPlace(ctx, service, place, dir, request)
	}

	service, err := local.taskService()
	if err != nil {
		return nil, task.Place{}, err
	}

	return local.validatedProjectPlace(
		ctx,
		service,
		task.Place{Pane: "", Session: "", Dir: "", Project: "", Task: ""},
		dir,
		request,
	)
}

func (local *Local) validatedProjectPlace(
	ctx context.Context,
	service *task.Service,
	from task.Place,
	dir string,
	request task.Request,
) (*task.Service, task.Place, error) {
	catalog, err := local.projectCatalog()
	if err != nil {
		return service, from, err
	}

	p, err := catalog.Resolve(ctx, dir)
	if err != nil {
		return service, from, oops.In("app").With("operation", "resolve_project").Wrap(err)
	}

	root := ""
	if p.Kind == project.KindGit {
		root = p.Root
	}

	if err := service.ValidateStart(root, request); err != nil {
		return service, from, oops.In("app").With("operation", "start_task").Wrap(err)
	}

	opened, err := project.NewSessions(local.server).Open(ctx, p, false)
	if err != nil {
		return service, from, oops.In("app").With("operation", "open_project").Wrap(err)
	}

	return service, task.Place{
		Pane:    from.Pane,
		Session: opened.Session.ID,
		Dir:     p.Root,
		Project: p.Root,
		Task:    "",
	}, nil
}

func (local *Local) offerTask(
	ctx context.Context,
	_ action.Caller,
	input action.OfferTask,
) (action.TaskOffered, error) {
	offered := action.TaskOffered{
		Project:    "",
		Harnesses:  nil,
		Locations:  nil,
		Current:    -1,
		NextNumber: 0,
		Branches:   nil,
		Refs:       nil,
		Starts:     nil,
	}

	catalog, err := local.projectCatalog()
	if err != nil {
		return offered, err
	}

	projects, err := catalog.List()
	if err != nil {
		return offered, oops.In("app").With("operation", "list_projects").Wrap(err)
	}

	projects = slices.DeleteFunc(
		projects,
		func(p project.Project) bool { return p.Kind != project.KindGit || p.Name != input.Project },
	)

	switch len(projects) {
	case 0:
		return offered, action.Wrap(action.CodeNotFound, ErrProjectNotHere)
	case 1:
	default:
		return offered, action.Wrap(action.CodeInvalidArgument, ErrProjectAmbiguous)
	}

	service, err := local.taskService()
	if err != nil {
		return offered, err
	}

	root := projects[0].Root

	offer, err := service.Offer(
		ctx,
		task.Place{Pane: "", Session: "", Dir: root, Project: root, Task: ""},
		input.Describe,
	)
	if err != nil {
		return offered, oops.In("app").With("operation", "offer_task").Wrap(err)
	}

	return ActionTaskOffer(offer), nil
}

func ActionTaskOffer(offer task.Offer) action.TaskOffered {
	offered := action.TaskOffered{
		Project:    offer.Project,
		Harnesses:  make([]string, 0, len(offer.Harnesses)),
		Locations:  make([]action.OfferedLocation, 0, len(offer.Locations)),
		Current:    offer.Current,
		NextNumber: offer.NextNumber,
		Branches:   offer.Branches,
		Refs:       make(map[string]action.OfferedRef, len(offer.Refs)),
		Starts:     offer.Starts,
	}

	for _, harness := range offer.Harnesses {
		offered.Harnesses = append(offered.Harnesses, harness.Name)
	}

	for _, location := range offer.Locations {
		offered.Locations = append(offered.Locations, action.OfferedLocation{
			Where: string(location.Where), Branch: location.Branch, Remote: location.Remote,
			Directory: location.Directory, Task: location.Task, TaskTitle: location.TaskTitle,
		})
	}

	for name, ref := range offer.Refs {
		offered.Refs[name] = action.OfferedRef{
			TimeUnix: ref.TimeUnix,
			Subject:  ref.Subject,
			Ahead:    ref.Ahead,
			Behind:   ref.Behind,
		}
	}

	return offered
}

func (local *Local) projectOf(
	ctx context.Context,
	from task.Place,
	dir string,
) (task.Place, error) {
	catalog, err := local.projectCatalog()
	if err != nil {
		return from, err
	}

	p, err := catalog.Resolve(ctx, dir)
	if err != nil {
		return from, oops.In("app").With("operation", "resolve_project").Wrap(err)
	}

	return task.Place{Pane: from.Pane, Session: "", Dir: p.Root, Project: p.Root, Task: ""}, nil
}

func (local *Local) projectPlace(
	ctx context.Context,
	from task.Place,
	dir string,
) (task.Place, error) {
	catalog, err := local.projectCatalog()
	if err != nil {
		return from, err
	}

	p, err := catalog.Resolve(ctx, dir)
	if err != nil {
		return from, oops.In("app").With("operation", "resolve_project").Wrap(err)
	}

	opened, err := project.NewSessions(local.server).Open(ctx, p, false)
	if err != nil {
		return from, oops.In("app").With("operation", "open_project").Wrap(err)
	}

	return task.Place{
		Pane:    from.Pane,
		Session: opened.Session.ID,
		Dir:     p.Root,
		Project: p.Root,
		Task:    "",
	}, nil
}

func (local *Local) openTab(
	ctx context.Context,
	caller action.Caller,
	_ action.OpenTab,
) (action.OpenedTab, error) {
	service, place, err := local.taskPlace(ctx, caller)
	if err != nil {
		return action.OpenedTab{}, err
	}

	if err := service.OpenTab(ctx, place); err != nil {
		return action.OpenedTab{}, oops.In("app").With("operation", "open_tab").Wrap(err)
	}

	return action.OpenedTab{}, nil
}

func (local *Local) relayoutTask(
	ctx context.Context,
	caller action.Caller,
	input action.RelayoutTask,
) (action.RelaidOutTask, error) {
	service, place, err := local.taskPlace(ctx, caller)
	if err != nil {
		return action.RelaidOutTask{Task: ""}, err
	}

	if place.Task == "" {
		return action.RelaidOutTask{Task: ""}, action.Wrap(action.CodeUnsupported, ErrNotInTask)
	}

	if err := service.Relayout(ctx, place, input.Layout); err != nil {
		return action.RelaidOutTask{
			Task: place.Task,
		}, oops.In("app").
			With("operation", "relayout_task").
			Wrap(err)
	}

	return action.RelaidOutTask{Task: place.Task}, nil
}

func (local *Local) openTaskPopup(
	ctx context.Context,
	caller action.Caller,
	_ action.OpenTaskPopup,
) (action.ToggledTaskPopup, error) {
	_, place, err := local.taskPlace(ctx, caller)
	if err != nil {
		return action.ToggledTaskPopup{Task: ""}, err
	}

	result := action.ToggledTaskPopup{Task: place.Task}

	client, err := local.callerClient(ctx, caller, place)
	if err != nil {
		return result, err
	}

	executable, err := seshExecutable()
	if err != nil {
		return result, err
	}

	if local.usesNativePopupAttach(ctx) {
		return result, local.openNativeTaskPopup(ctx, caller, place, client, executable)
	}

	clientTermBytes, _ := client.Format(ctx, "#{client_termname}")
	resolvedTerm := task.ResolvePopupTerm(string(clientTermBytes))

	outerSocket := local.server.Endpoint().SocketPath
	local.saveTaskPopupCommand(ctx, executable, outerSocket)

	args := local.taskPopupExecArgs(outerSocket)
	programArgs := taskPopupProgramArgs(executable, outerSocket, args)

	var options gotmux.PopupOptions

	options.Program = gotmux.Exec(programArgs[0], programArgs[1:]...)
	options.Dir = task.CanonicalPopupDir(place.Dir)
	options.Width = strconv.Itoa(popupWidthShare) + "%"
	options.Height = strconv.Itoa(popupHeightShare) + "%"
	options.X = "C"
	options.Y = "C"
	options.CloseOnExit = true
	options.TmuxEnv = map[string]string{
		"TERM":                    resolvedTerm,
		task.PopupOuterSocketEnv:  outerSocket,
		task.PopupOuterClientEnv:  string(client.Name()),
		task.PopupOuterSessionEnv: string(place.Session),
		task.PopupOuterWindowEnv:  string(place.Window),
		task.PopupOuterPaneEnv:    string(place.Pane),
		task.PopupOuterDirEnv:     place.Dir,
		task.PopupOuterTermEnv:    string(clientTermBytes),
		task.PopupOuterTaskEnv:    place.Task,
	}

	if err := client.Popup(ctx, options); err != nil {
		if popupAlreadyOpen(err) {
			return result, nil
		}

		return result, oops.In("app").With("operation", "open_task_popup").Wrap(err)
	}

	return result, nil
}

func (local *Local) PrepareTaskPopupExec(
	ctx context.Context,
	req TaskPopupExecRequest,
) (TaskPopupExecPlan, error) {
	outerSocket := req.OuterSocket
	if outerSocket == "" {
		outerSocket = local.server.Endpoint().SocketPath
	}

	target, err := local.resolvePopupExecTarget(ctx, outerSocket, req)
	if err != nil {
		return TaskPopupExecPlan{}, err
	}

	width := req.Width
	if width <= 0 {
		width = defaultPopupExecCols
	}

	height := req.Height
	if height <= 0 {
		height = defaultPopupExecRows
	}

	resolvedTerm := task.ResolvePopupTerm(req.OuterTerm)

	popup, err := local.openPopupServerWithEnv(req.TmuxEnv)
	if err != nil {
		return TaskPopupExecPlan{}, err
	}

	executable, err := seshExecutable()
	if err != nil {
		return TaskPopupExecPlan{}, err
	}

	handoff := task.PopupHandoff{
		Executable:   executable,
		PopupSocket:  local.cfg.Tasks.PopupSocket,
		OuterSocket:  outerSocket,
		OuterClient:  req.OuterClient,
		OuterSession: req.OuterSession,
		PopupClient:  req.PopupTTY,
	}
	if _, err := task.NewPopupServer(popup).EnsureSessionTarget(
		ctx,
		local.cfg.Tasks,
		target,
		gotmux.Size{Width: width, Height: height},
		resolvedTerm,
		handoff,
	); err != nil {
		return TaskPopupExecPlan{}, oops.In("app").With("operation", "open_task_popup").Wrap(err)
	}

	tmuxBin, err := tmuxserver.ResolveBinary(outerSocket, req.TmuxEnv)
	if err != nil {
		return TaskPopupExecPlan{}, oops.In("app").With("operation", "open_task_popup").Wrap(err)
	}

	return TaskPopupExecPlan{
		Argv: []string{
			tmuxBin,
			"-u",
			"-L",
			local.cfg.Tasks.PopupSocket,
			"-f",
			local.popupConfigFile(),
			"attach-session",
			"-d",
			"-t",
			"=" + target.SessionName,
		},
		Env: []string{
			"TERM=" + resolvedTerm,
			"TMUX",
			"TMUX_PANE",
		},
		SessionName: target.SessionName,
	}, nil
}

func (local *Local) PruneOrphanedPopups(ctx context.Context, tmuxEnv string) error {
	var parkedErr error
	if err := task.NewParkedPopups(local.server).PruneOrphaned(ctx); err != nil {
		parkedErr = oops.In("app").With("operation", "prune_task_popups").Wrap(err)
	}

	popup, err := local.openPopupServerWithEnv(tmuxEnv)
	if err != nil {
		return errors.Join(parkedErr, err)
	}

	if err := task.NewPopupServer(popup).PruneOrphaned(ctx, local.server); err != nil {
		return errors.Join(
			parkedErr,
			oops.In("app").With("operation", "prune_task_popups").Wrap(err),
		)
	}

	return parkedErr
}

func (local *Local) HandoffPopup(
	ctx context.Context,
	popupSocket string,
	popupClient string,
	key string,
	reopen bool,
) error {
	if popupSocket == "" {
		popupSocket = local.cfg.Tasks.PopupSocket
	}

	popup, err := tmuxserver.OpenNamed(local.server.Endpoint().SocketPath, popupSocket, "/dev/null")
	if err != nil {
		return oops.In("app").With("operation", "open_popup_server").Wrap(err)
	}

	outerSocket, outerClient := readPopupClientHandoff(ctx, popup, popupClient)
	if popupClient != "" {
		_ = popup.Options().UnsetUser(ctx, task.PopupClientHandoffOption(popupClient))
	}

	if outerClient == "" {
		detachPopupClient(ctx, popup, popupClient)

		return nil
	}

	if outerSocket == "" {
		outerSocket = local.server.Endpoint().SocketPath
	}

	outer, err := tmuxserver.OpenInteractive(outerSocket)
	if err != nil {
		return oops.In("app").With("operation", "open_outer_server").Wrap(err)
	}

	clientHandle, err := outer.ClientHandle(gotmux.ClientName(outerClient))
	if err != nil {
		detachPopupClient(ctx, popup, popupClient)

		return oops.In("app").With("operation", "popup_handoff_client").Wrap(err)
	}

	if err := runPopupHandoff(ctx, outer, clientHandle, key, reopen); err != nil {
		return oops.In("app").With("operation", "popup_handoff_key").Wrap(err)
	}

	return nil
}

func runPopupHandoff(
	ctx context.Context,
	outer *gotmux.Server,
	clientHandle gotmux.Client,
	key string,
	reopen bool,
) error {
	var keys []string

	if key != "" {
		if !gotmux.Key(key).Valid() {
			return oops.In("app").
				With("operation", "validate_popup_handoff").
				Wrap(gotmux.ErrInvalidArgument)
		}

		keys = append(keys, key)
	}

	if reopen {
		keys = append(keys, popupDetachKey)
	}

	if len(keys) == 0 {
		if err := outer.Batch().ClosePopup(clientHandle).Run(ctx); err != nil {
			return oops.In("app").With("operation", "close_popup").Wrap(err)
		}

		return nil
	}

	clientName := string(clientHandle.Name())

	closeCmd, err := gotmux.NewCommand("display-popup", "-C", "-c", clientName)
	if err != nil {
		return oops.In("app").With("operation", "build_popup_handoff").Wrap(err)
	}

	// Dispatch handed-off keys via run-shell -b -C so closing a downstream popup (e.g. picker
	// exiting with SIGHUP/129 on session switch) does not block or fail this handoff command.
	dispatchCmd, err := gotmux.NewCommand(
		"run-shell",
		"-b",
		"-C",
		popupHandoffKeyCommands(clientName, keys),
	)
	if err != nil {
		return oops.In("app").With("operation", "build_popup_handoff").Wrap(err)
	}

	seq, err := gotmux.Sequence(closeCmd, dispatchCmd)
	if err != nil {
		return oops.In("app").With("operation", "build_popup_handoff").Wrap(err)
	}

	if _, err := outer.RunSequence(ctx, seq); err != nil {
		return oops.In("app").With("operation", "dispatch_popup_handoff").Wrap(err)
	}

	return nil
}

func popupHandoffKeyCommands(clientName string, keys []string) string {
	quotedClient := tmuxPopupWord(clientName)
	commands := make([]string, 0, len(keys))

	for _, key := range keys {
		commands = append(
			commands,
			"send-keys -K -c "+quotedClient+" -- "+tmuxPopupWord(key),
		)
	}

	return strings.Join(commands, " ; ")
}

func popupAlreadyOpen(err error) bool {
	command, ok := errors.AsType[*gotmux.CommandError](err)

	return ok && bytes.Contains(command.Result.Stderr, []byte("already has a modal pane"))
}

func (local *Local) resolvePopupExecTarget(
	ctx context.Context,
	outerSocket string,
	req TaskPopupExecRequest,
) (task.PopupTarget, error) {
	if req.OuterTask != "" {
		record, err := local.taskRecord(ctx, req.OuterTask)
		if err != nil {
			return task.PopupTarget{}, err
		}

		return task.PopupTarget{
			SessionName:        task.PopupSessionName(record.ID),
			Directory:          record.Directory,
			TaskID:             record.ID,
			Env:                task.Env(record),
			ClientEnv:          req.ClientEnv,
			ExistingServerOnly: req.ExistingServerOnly,
		}, nil
	}

	dir := task.CanonicalPopupDir(req.OuterDir)
	name := task.ScopedPopupSessionName(
		local.cfg.Tasks.PopupScope,
		outerSocket,
		req.OuterWindow,
		req.OuterSession,
		dir,
	)

	return task.PopupTarget{
		SessionName:        name,
		Directory:          dir,
		TaskID:             "",
		Env:                nil,
		ClientEnv:          req.ClientEnv,
		ExistingServerOnly: req.ExistingServerOnly,
	}, nil
}

func (local *Local) usesNativePopupAttach(ctx context.Context) bool {
	if local.cfg.Tasks.PopupConfig != "" {
		return false
	}

	return tmuxserver.SupportsPopupAttach(ctx, local.server)
}

func (local *Local) openNativeTaskPopup(
	ctx context.Context,
	caller action.Caller,
	place task.Place,
	client gotmux.Client,
	executable string,
) error {
	local.saveNativeTaskPopupCommand(ctx, executable)

	parked := task.NewParkedPopups(local.server)

	modalPane, _ := parked.WindowModalPane(ctx, place.Window)
	if modalPane != "" && modalPane == place.Pane {
		if err := parked.CloseModal(ctx, client); err != nil {
			return oops.In("app").With("operation", "close_task_popup").Wrap(err)
		}

		return nil
	}

	target, err := local.resolveNativePopupTarget(ctx, place)
	if err != nil {
		return err
	}

	size := popupInteriorSize(caller.Width, caller.Height)

	paneID, isPlaceholder, err := parked.EnsurePane(ctx, target, size)
	if err != nil {
		return oops.In("app").With("operation", "open_task_popup").Wrap(err)
	}

	if err := local.attachAndBindNativePopup(
		ctx,
		place,
		client,
		target,
		paneID,
		isPlaceholder,
	); err != nil {
		return err
	}

	_ = parked.PruneOrphaned(ctx)

	return nil
}

func (local *Local) attachAndBindNativePopup(
	ctx context.Context,
	place task.Place,
	client gotmux.Client,
	target task.PopupTarget,
	paneID gotmux.PaneID,
	isPlaceholder bool,
) error {
	parked := task.NewParkedPopups(local.server)

	if !isPlaceholder {
		if err := parked.BindOption(
			ctx,
			local.cfg.Tasks.PopupScope,
			place.Window,
			place.Session,
			target.Directory,
			target.TaskID,
			paneID,
		); err != nil {
			return oops.In("app").With("operation", "bind_task_popup").Wrap(err)
		}
	}

	if err := parked.Attach(
		ctx,
		client,
		paneID,
		popupWidthShare,
		popupHeightShare,
	); err != nil {
		if popupAlreadyOpen(err) {
			return nil
		}

		return oops.In("app").With("operation", "open_task_popup").Wrap(err)
	}

	if isPlaceholder {
		attachedPane, modalErr := parked.WindowModalPane(ctx, place.Window)
		if modalErr == nil && attachedPane != "" {
			_ = parked.BindOption(
				ctx,
				local.cfg.Tasks.PopupScope,
				place.Window,
				place.Session,
				target.Directory,
				target.TaskID,
				attachedPane,
			)
		}
	}

	return nil
}

func (local *Local) resolveNativePopupTarget(
	ctx context.Context,
	place task.Place,
) (task.PopupTarget, error) {
	if place.Task != "" {
		record, err := local.taskRecord(ctx, place.Task)
		if err != nil {
			return task.PopupTarget{}, err
		}

		return task.PopupTarget{
			SessionName:        task.PopupSessionName(record.ID),
			Directory:          record.Directory,
			TaskID:             record.ID,
			Env:                task.Env(record),
			ClientEnv:          nil,
			ExistingServerOnly: false,
		}, nil
	}

	dir := task.CanonicalPopupDir(place.Dir)
	name := task.ParkedPopupWindowName(
		local.cfg.Tasks.PopupScope,
		string(place.Window),
		string(place.Session),
		dir,
		"",
	)

	return task.PopupTarget{
		SessionName:        name,
		Directory:          dir,
		TaskID:             "",
		Env:                nil,
		ClientEnv:          nil,
		ExistingServerOnly: false,
	}, nil
}

func (local *Local) saveNativeTaskPopupCommand(ctx context.Context, executable string) {
	if local.cfg.Source().Path == "-" {
		return
	}

	command := local.nativeTaskPopupCommand(executable)
	_ = local.server.Options().SetUser(ctx, setup.TaskPopupCommandOption, command)
}

func (local *Local) nativeTaskPopupCommand(executable string) string {
	fallbackWords := []string{setup.ShellWord(executable), "task", "popup"}

	source := local.cfg.Source()
	if source.WithoutConfig {
		fallbackWords = append(fallbackWords, "--no-config")
	} else if source.Path != "" && source.Path != "-" {
		fallbackWords = append(fallbackWords, "--config", setup.ShellWord(source.Path))
	}

	fallbackWords = append(
		fallbackWords,
		"--client", "'#{client_name}'",
		"--pane", "'#{pane_id}'",
		"--client-session", "'#{session_id}'",
		"--client-width", "'#{client_width}'",
		"--client-height", "'#{client_height}'",
		"--"+setup.BindingFlag,
	)

	openCond := "#{&&:#{" + task.OptionPopupPane + "}," +
		"#{==:#{window_modal_pane},#{" + task.OptionPopupPane + "}}}"
	aliveCond := "#{&&:#{" + task.OptionPopupPane + "}," +
		"#{&&:#{||:#{!:#{" + task.OptionPopupDir + "}}," +
		"#{==:#{" + task.OptionPopupDir + "},#{pane_current_path}}}," +
		"#{m:*_#{" + task.OptionPopupPane + "}_*,_#{S:#{W:#{P:#{pane_id}_}}}}}}"
	attachCmd := "display-popup -E -x C -y C -w " +
		strconv.Itoa(popupWidthShare) + "% -h " +
		strconv.Itoa(popupHeightShare) + "% -p \"#{" + task.OptionPopupPane + "}\""
	fallbackCmd := "run-shell -b " + tmuxPopupWord(strings.Join(fallbackWords, " "))

	return `if-shell -F "` + openCond + `" { display-popup -C } { ` +
		`if-shell -F "` + aliveCond + `" { ` + attachCmd + ` } { ` + fallbackCmd + ` } }`
}

func popupInteriorSize(widthRaw string, heightRaw string) gotmux.Size {
	clientWidth, _ := strconv.Atoi(strings.TrimSpace(widthRaw))
	clientHeight, _ := strconv.Atoi(strings.TrimSpace(heightRaw))

	if clientWidth <= 0 || clientHeight <= 0 {
		return gotmux.Size{Width: defaultPopupExecCols, Height: defaultPopupExecRows}
	}

	width := max((clientWidth*popupWidthShare)/popupPercentBase-popupBorderCells, 1)
	height := max((clientHeight*popupHeightShare)/popupPercentBase-popupBorderCells, 1)

	return gotmux.Size{Width: width, Height: height}
}

func (local *Local) saveTaskPopupCommand(
	ctx context.Context,
	executable string,
	outerSocket string,
) {
	if local.cfg.Source().Path == "-" {
		return
	}

	command := local.taskPopupCommand(executable, outerSocket)
	_ = local.server.Options().SetUser(ctx, setup.TaskPopupCommandOption, command)
}

func (local *Local) taskPopupCommand(executable string, outerSocket string) string {
	base := []string{
		"display-popup",
		"-E",
		"-x",
		"C",
		"-y",
		"C",
		"-w",
		strconv.Itoa(popupWidthShare) + "%",
		"-h",
		strconv.Itoa(popupHeightShare) + "%",
		"-d",
		"##{pane_current_path}",
		"-e",
		task.PopupOuterSocketEnv + "=#{socket_path}",
		"-e",
		task.PopupOuterClientEnv + "=#{client_name}",
		"-e",
		task.PopupOuterSessionEnv + "=#{session_id}",
		"-e",
		task.PopupOuterWindowEnv + "=#{window_id}",
		"-e",
		task.PopupOuterPaneEnv + "=#{pane_id}",
		"-e",
		task.PopupOuterTermEnv + "=#{client_termname}",
		"-e",
		task.PopupOuterTaskEnv + "=#{@sesh_task}",
		"--",
	}

	args := local.taskPopupExecArgs("#{socket_path}")
	program := taskPopupProgramArgs(executable, outerSocket, args)

	quoted := make([]string, 0, len(base)+len(program))
	for _, word := range base {
		quoted = append(quoted, tmuxPopupWord(word))
	}

	for _, word := range program {
		quoted = append(quoted, tmuxPopupWord(word))
	}

	return strings.Join(quoted, " ")
}

func (local *Local) taskPopupExecArgs(socketArg string) []string {
	args := []string{"task", popupExecVerb, "--socket", socketArg}

	source := local.cfg.Source()
	if source.WithoutConfig {
		args = append(args, "--no-config")
	} else if source.Path != "" && source.Path != "-" {
		args = append(args, "--config", source.Path)
	}

	return args
}

func taskPopupProgramArgs(executable string, tmuxSocket string, args []string) []string {
	if shim, ok := pickeripc.ShimExecutable(executable); ok {
		if ipcSocket := pickeripc.SocketPath("", tmuxSocket); ipcSocket != "" {
			return slices.Concat(
				[]string{shim, "--ipc-socket", ipcSocket, "--fallback", executable, "--"},
				args,
			)
		}
	}

	return append([]string{executable}, args...)
}

func tmuxPopupWord(word string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`).Replace(word) + `"`
}

func detachPopupClient(ctx context.Context, popup *gotmux.Server, popupClient string) {
	detachArgs := []string{"detach-client"}
	if popupClient != "" {
		detachArgs = append(detachArgs, "-t", popupClient)
	}

	if detachCmd, cmdErr := gotmux.NewCommand(detachArgs[0], detachArgs[1:]...); cmdErr == nil {
		_, _ = popup.Run(ctx, detachCmd)
	}
}

func readPopupClientHandoff(
	ctx context.Context,
	popup *gotmux.Server,
	popupClient string,
) (string, string) {
	if popupClient == "" {
		return "", ""
	}

	val, err := popup.Options().User(ctx, task.PopupClientHandoffOption(popupClient))
	if err != nil {
		return "", ""
	}

	raw, ok := val.Effective.Get()
	if !ok {
		return "", ""
	}

	outerSocket, outerClient, _ := strings.Cut(raw, "\t")

	return strings.TrimSpace(outerSocket), strings.TrimSpace(outerClient)
}

func seshExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", oops.In("app").With("operation", "resolve_executable").Wrap(err)
	}

	return executable, nil
}

func (local *Local) popupConfigFile() string {
	if local.cfg.Tasks.PopupConfig != "" {
		expanded, _ := session.ExpandHomePath(local.cfg.Tasks.PopupConfig)

		return expanded
	}

	return "/dev/null"
}

func (local *Local) openPopupServer() (*gotmux.Server, error) {
	return local.openPopupServerWithEnv("")
}

func (local *Local) openPopupServerWithEnv(tmuxEnv string) (*gotmux.Server, error) {
	configFile := local.popupConfigFile()

	var (
		server *gotmux.Server
		err    error
	)

	if tmuxEnv != "" {
		server, err = tmuxserver.OpenNamedWithEnv(
			local.server.Endpoint().SocketPath,
			local.cfg.Tasks.PopupSocket,
			configFile,
			tmuxEnv,
		)
	} else {
		server, err = tmuxserver.OpenNamed(
			local.server.Endpoint().SocketPath,
			local.cfg.Tasks.PopupSocket,
			configFile,
		)
	}

	if err != nil {
		return nil, oops.In("app").With("operation", "open_popup_server").Wrap(err)
	}

	return server, nil
}

func (local *Local) taskPlace(
	ctx context.Context,
	caller action.Caller,
) (*task.Service, task.Place, error) {
	service, err := local.taskService()
	if err != nil {
		return nil, task.Place{}, err
	}

	pane := caller.Pane
	if pane == "" {
		pane = os.Getenv(paneEnvironment)
	}

	if pane == "" {
		return nil, task.Place{}, action.Wrap(action.CodeUnavailable, action.ErrClientRequired)
	}

	place, err := service.Locate(ctx, gotmux.PaneID(pane))
	if err != nil {
		return nil, task.Place{}, oops.In("app").With("operation", "locate_task_pane").Wrap(err)
	}

	return service, place, nil
}

func (local *Local) callerClient(
	ctx context.Context,
	caller action.Caller,
	place task.Place,
) (gotmux.Client, error) {
	if caller.Client != "" {
		client, err := local.server.Client(ctx, gotmux.ClientName(caller.Client))
		if err != nil {
			return gotmux.Client{}, oops.In("app").
				With("operation", "resolve_client").
				Wrap(errors.Join(session.ErrInvokingClientUnavailable, err))
		}

		return client, nil
	}

	clients, err := local.server.Clients(ctx)
	if err != nil {
		return gotmux.Client{}, oops.In("app").With("operation", "resolve_client").Wrap(err)
	}

	var showing []gotmux.ClientInfo

	for _, info := range clients {
		if id, ok := info.SessionID.Get(); ok && id == place.Session && !info.Control {
			showing = append(showing, info)
		}
	}

	if len(showing) != 1 {
		return gotmux.Client{}, session.ErrInvokingClientUnavailable
	}

	return showing[0].Handle(), nil
}
