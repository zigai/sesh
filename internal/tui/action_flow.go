package tui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/rs/zerolog"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/session"
)

var (
	errActionsUnavailable = errors.New("no action dispatcher configured")
	errUnknownAction      = errors.New("unknown action")
	errEmptyParam         = errors.New("value cannot be empty")
)

var actionOperations = map[action.ID]tuiLogOperation{
	action.SessionCreate.ID:   tuiOperationCreateSession,
	action.SessionRename.ID:   tuiOperationRenameSession,
	action.SessionKill.ID:     tuiOperationKillSession,
	action.SessionDelete.ID:   tuiOperationDeleteSession,
	action.SnapshotSave.ID:    tuiOperationSnapshotSession,
	action.SnapshotRestore.ID: tuiOperationRestoreSavedSession,
	action.SessionSwitch.ID:   tuiOperationEnterLiveSession,
}

type pendingAction struct {
	entry         action.Entry
	subject       action.Subject
	batchSubjects []action.Subject
	values        action.Values
	param         action.Param
}

type actionResultMsg struct {
	request pendingAction
	output  any
	err     error
	elapsed time.Duration
}

func actionOperation(id action.ID) tuiLogOperation {
	if operation, ok := actionOperations[id]; ok {
		return operation
	}

	return tuiOperationRunAction
}

func (m *Model) invokeAction(id action.ID, values action.Values) func() (tea.Model, tea.Cmd) {
	entry, ok := action.Lookup(id)
	if !ok {
		m.setErrorStatusf("%s: %v", id, errUnknownAction)

		return func() (tea.Model, tea.Cmd) { return m, nil }
	}

	descriptor := entry.Describe()

	var batchSubjects []action.Subject
	if supportsBatchAgentAction(id) && m.displayMode == displayModeAgents &&
		len(m.markedAgents) > 0 {
		batchSubjects = m.markedAgentSubjects(descriptor)
	}

	var (
		subject    action.Subject
		hasSubject bool
	)

	if len(batchSubjects) > 0 {
		subject, hasSubject = batchSubjects[0], true
	} else {
		subject, hasSubject = m.actionSubject(descriptor)
	}

	if descriptor.InPicker {
		if err := m.pickerActionError(id); err != nil {
			m.setErrorStatusf("%s unavailable: %v", descriptor.Title, err)

			return func() (tea.Model, tea.Cmd) { return m, nil }
		}
	} else if !hasSubject {
		return nil
	} else if err := m.actionAvailable(descriptor, subject); err != nil {
		m.setErrorStatusf("%s unavailable: %v", descriptor.Title, err)

		return func() (tea.Model, tea.Cmd) { return m, nil }
	}

	request := pendingAction{
		entry:         entry,
		subject:       subject,
		batchSubjects: batchSubjects,
		values:        maps.Clone(values),
		param:         emptyParam(),
	}
	if request.values == nil {
		request.values = action.Values{}
	}

	if query := strings.TrimSpace(m.textInput.Value()); query != "" {
		for _, param := range descriptor.Params {
			if param.FromQuery && !request.values.Has(param.Name) {
				request.values.Set(param.Name, query)
			}
		}
	}

	return m.continueAction(request)
}

func (m *Model) runAction(
	definition action.Entry,
	subject action.Subject,
	values action.Values,
) func() (tea.Model, tea.Cmd) {
	descriptor := definition.Describe()
	if err := m.actionAvailable(descriptor, subject); err != nil {
		m.setErrorStatusf("%s unavailable: %v", descriptor.Title, err)

		return func() (tea.Model, tea.Cmd) { return m, nil }
	}

	return m.dispatchAction(
		pendingAction{
			entry:         definition,
			subject:       subject,
			batchSubjects: nil,
			values:        values,
			param:         emptyParam(),
		},
	)
}

func (m *Model) actionAvailable(descriptor action.Descriptor, subject action.Subject) error {
	if m.deps.Actions == nil {
		return errActionsUnavailable
	}

	if err := descriptor.Available(
		action.Env{Accepts: m.deps.Actions.Accepts},
		subject,
	); err != nil {
		return oops.In("tui").With("action", string(descriptor.ID)).Wrap(err)
	}

	return nil
}

func (m *Model) inboxSubject(descriptor action.Descriptor) (action.Subject, bool) {
	none := action.Subject{At: action.Local(), Sessions: nil, Pane: "", Task: ""}

	found, ok := m.selectedInboxItem()
	if !ok || (descriptor.Subject == action.SubjectTask && found.kind != inboxTaskRow) {
		return none, false
	}

	if descriptor.Subject == action.SubjectTask {
		at := action.Local()
		if found.host.origin == session.OriginSSH {
			at = action.Peer(found.host.identity.ConnectionID)
		}

		return action.Subject{
			At:       at,
			Sessions: nil,
			Pane:     string(found.live.AgentPane),
			Task:     found.live.Record.ID,
		}, true
	}

	if found.owner.ID == "" || (found.kind == inboxTaskRow && found.live.AgentPane == "") {
		return none, false
	}

	subject := action.SubjectOf(found.owner)
	subject.Pane = found.agent.PaneID

	return subject, true
}

func (m *Model) actionSubject(descriptor action.Descriptor) (action.Subject, bool) {
	if descriptor.Subject == action.SubjectNone {
		return action.Subject{At: action.Local(), Sessions: nil, Pane: "", Task: ""}, true
	}

	if m.cursor >= len(m.filtered) {
		return action.Subject{At: action.Local(), Sessions: nil, Pane: "", Task: ""}, false
	}

	selected := m.filtered[m.cursor]

	if m.displayMode == displayModeInbox {
		return m.inboxSubject(descriptor)
	}

	subject := action.SubjectOf(selected)

	if row := m.selectedListRow(); row.isAgent() && row.agentIndex < len(selected.Agents) {
		subject.Pane = selected.Agents[row.agentIndex].PaneID
	}

	return subject, true
}

func (m *Model) continueAction(request pendingAction) func() (tea.Model, tea.Cmd) {
	descriptor := request.entry.Describe()
	if descriptor.ID == action.SessionMoveWindow.ID && !request.values.Has("destination") {
		return m.beginTabMove(request.subject)
	}

	for _, param := range descriptor.Params {
		if prompted(param) && !request.values.Has(param.Name) {
			return m.promptParam(request, param)
		}
	}

	if action.PolicyFor(m.config, descriptor).Confirm {
		m.pending = &request
		m.confirmYes = false
		m.dialog = dialogConfirm

		return func() (tea.Model, tea.Cmd) { return m, nil }
	}

	return m.dispatchAction(request)
}

func prompted(param action.Param) bool {
	if param.Kind != action.ParamText && param.Kind != action.ParamPath {
		return false
	}

	return param.Required || param.Suggest != action.SuggestionNone
}

func (m *Model) promptParam(request pendingAction, param action.Param) func() (tea.Model, tea.Cmd) {
	request.param = param

	if param.Kind != action.ParamPath {
		m.pending = &request
		m.dialog = dialogInputText
		m.textInput.Blur()
		m.textParamInput.SetValue(param.Default)
		m.textParamInput.CursorEnd()

		return func() (tea.Model, tea.Cmd) { return m, m.textParamInput.Focus() }
	}

	suggested, err := m.suggestedPath(request, param)
	if err != nil {
		logTUIFailure(m.operationContext(), tuiOperationResolveWorkingDirectory, err)
		m.setErrorStatusf("getting current directory: %v", err)

		return func() (tea.Model, tea.Cmd) { return m, nil }
	}

	m.pending = &request
	m.dialog = dialogInputPath
	m.textInput.Blur()
	m.setPathInputValue(suggested)
	m.refreshPathSuggestions()

	return func() (tea.Model, tea.Cmd) { return m, m.pathInput.Focus() }
}

func (m *Model) suggestedPath(request pendingAction, param action.Param) (string, error) {
	if param.Suggest != action.SuggestionSessionDirectory {
		return param.Default, nil
	}

	cwd, err := m.deps.Sessions.WorkingDirectory()
	if err != nil {
		return "", oops.In("tui").With("operation", "suggest_path").Wrap(err)
	}

	return session.DefaultCreateSessionDirectory(
		cwd,
		request.values.String("name"),
		m.config.Settings.DefaultSessionPathSuggestion,
	), nil
}

func (m *Model) submitParam(value string) func() (tea.Model, tea.Cmd) {
	if m.pending == nil {
		m.closeActionDialog()

		return func() (tea.Model, tea.Cmd) { return m, m.textInput.Focus() }
	}

	request := *m.pending
	param := request.param

	value = strings.TrimSpace(value)
	if value == "" && param.Required {
		m.setErrorStatusf("%s: %s: %v", request.entry.Describe().Title, param.Usage, errEmptyParam)

		return func() (tea.Model, tea.Cmd) { return m, nil }
	}

	request.values.Set(param.Name, value)

	if m.createsMissingPath(request, value) {
		request.values.Set(param.CreateWith, "true")
	}

	request.param = emptyParam()

	m.closeActionDialog()
	m.clearStatus()

	next := m.continueAction(request)

	return func() (tea.Model, tea.Cmd) {
		model, cmd := next()
		if m.dialog != dialogNone {
			return model, cmd
		}

		return model, tea.Batch(m.textInput.Focus(), cmd)
	}
}

func (m *Model) confirmPending() func() (tea.Model, tea.Cmd) {
	request := m.pending
	m.closeActionDialog()

	if request == nil {
		return func() (tea.Model, tea.Cmd) { return m, nil }
	}

	return m.dispatchAction(*request)
}

func (m *Model) cancelAction() func() (tea.Model, tea.Cmd) {
	m.closeActionDialog()

	return func() (tea.Model, tea.Cmd) { return m, m.textInput.Focus() }
}

func (m *Model) closeActionDialog() {
	m.dialog = dialogNone
	m.pending = nil
	m.textParamInput.SetValue("")
	m.textParamInput.Blur()
	m.pathInput.Blur()
	m.pathSuggestions = nil
	m.pathSuggestionIndex = 0
	m.pathSuggestionTop = 0
	m.pathState = pathUnknown
}

func (m *Model) dispatchAction(request pendingAction) func() (tea.Model, tea.Cmd) {
	descriptor := request.entry.Describe()
	if descriptor.InPicker {
		return m.runPickerAction(request)
	}

	if len(request.batchSubjects) > 0 {
		return m.dispatchBatchAction(request)
	}

	input, err := request.entry.BindAny(request.subject, request.values)
	if err != nil {
		logTUIFailure(
			m.operationContext(),
			actionOperation(descriptor.ID),
			err,
			actionLogDetails(descriptor.ID, request.subject, 0),
		)
		m.setErrorStatusf("%s failed: %v", descriptor.Title, err)

		return func() (tea.Model, tea.Cmd) { return m, nil }
	}

	if move, ok := input.(action.MoveWindow); ok && m.tabMove != nil &&
		m.tabMove.destination != nil {
		move.Destination = action.RefOf(*m.tabMove.destination)
		input = move
	}

	m.clearStatus()

	if descriptor.ID == action.SessionDelete.ID {
		m.hideDeletingSessions(request.subject.Sessions)
	}

	ctx := m.operationContext()
	invocation := action.Invocation{
		Action: descriptor.ID,
		At:     request.subject.At,
		Caller: action.Caller{Client: "", Pane: "", Session: "", Width: "", Height: ""},
		Input:  input,
	}

	return func() (tea.Model, tea.Cmd) {
		return m, func() tea.Msg {
			if !m.lifecycle.BeginWorker() {
				return nil
			}
			defer m.lifecycle.EndWorker()

			started := time.Now()
			output, err := action.RunAny(ctx, m.deps.Actions, invocation)

			return actionResultMsg{
				request: request,
				output:  output,
				err:     err,
				elapsed: time.Since(started),
			}
		}
	}
}

func (m *Model) handleActionResult(msg actionResultMsg) (tea.Model, tea.Cmd) {
	descriptor := msg.request.entry.Describe()
	operation := actionOperation(descriptor.ID)
	ctx := m.operationContext()
	details := actionLogDetails(descriptor.ID, msg.request.subject, msg.elapsed)

	if descriptor.ID == action.SessionDelete.ID {
		m.finishDeletingSessions(msg.request.subject.Sessions, msg.err == nil)
	}

	if descriptor.ID == action.SessionMoveWindow.ID && m.tabMove != nil {
		switch {
		case msg.err == nil:
			logTUIEvent(ctx, operation, tuiLogOutcomeSuccess, details)
		case !outcomeLogged(msg.err):
			logTUIFailure(ctx, operation, msg.err, details)
		}

		cmd := m.finishTabMove(msg)

		return m, cmd
	}

	if msg.err != nil {
		if cmd, recovered := m.recoverActionFailure(msg); recovered {
			return m, cmd
		}

		code := action.CodeOf(msg.err)
		logActionFailure(ctx, operation, code, msg.err, details)

		if code == action.CodePartial {
			m.statusMessage = fmt.Sprintf("%s incomplete: %v", descriptor.Title, msg.err)
			m.statusLevel = statusDegraded

			cmd := m.refreshSessions()

			return m, cmd
		}

		m.setErrorStatusf("%s failed: %v", descriptor.Title, msg.err)

		if code == action.CodeUncertain {
			cmd := m.refreshSessions()

			return m, cmd
		}

		return m, nil
	}

	logTUIEvent(ctx, operation, tuiLogOutcomeSuccess, details)
	m.clearStatus()

	cmd := m.followAction(msg)

	return m, cmd
}

func (m *Model) recoverActionFailure(msg actionResultMsg) (tea.Cmd, bool) {
	if msg.request.entry.Describe().ID != action.SessionCreate.ID ||
		action.CodeOf(msg.err) != action.CodeAlreadyExists {
		return nil, false
	}

	name := msg.request.values.String("name")
	for _, row := range m.sessions {
		if !row.Saved() && row.Name == name && action.LocationOf(row) == msg.request.subject.At {
			logTUIEvent(m.operationContext(), tuiOperationCreateSession, tuiLogOutcomeSuccess)

			return m.runLiveSessionAction(row), true
		}
	}

	return nil, false
}

func (m *Model) followAction(msg actionResultMsg) tea.Cmd {
	at := msg.request.subject.At

	switch output := msg.output.(type) {
	case action.CreatedSession:
		if at.Kind == action.LocationLocal {
			return m.runLiveSessionAction(output.Session.Session(at))
		}
	case action.SwitchedSession:
		if at.Kind == action.LocationOrigin {
			m.result = Result{Action: ExitActionDetachOrigin}

			return tea.Quit
		}
	case action.RestoredSnapshot:
		if at.Kind == action.LocationLocal && len(output.Sessions) == 1 {
			return m.runLiveSessionAction(output.Sessions[0].Session(at))
		}
	case action.RenamedSession:
		previous := msg.request.subject.Sessions[0].HistoryIdentity()
		renamed := previous
		renamed.Name = output.Name

		m.recordActionState(
			func(current *session.State) { current.RenameSession(previous, renamed) },
		)
	case action.DeletedSession:
		deleted := msg.request.subject.Sessions[0].HistoryIdentity()

		m.recordActionState(func(current *session.State) { current.DeleteSession(deleted) })
	case action.StartedTaskMerge, action.StartedTaskAction:
		return tea.Batch(m.refreshSessions(), m.taskRunTickCommand(true))
	case action.ResumedAgent:
		return m.followResume(at, output)
	}

	return m.refreshSessions()
}

func (m *Model) dispatchBatchAction(request pendingAction) func() (tea.Model, tea.Cmd) {
	subjects := slices.Clone(request.batchSubjects)
	values := maps.Clone(request.values)

	m.clearStatus()

	ctx := m.operationContext()

	return func() (tea.Model, tea.Cmd) {
		return m, func() tea.Msg {
			if !m.lifecycle.BeginWorker() {
				return nil
			}
			defer m.lifecycle.EndWorker()

			return m.runBatchSubjects(ctx, request, subjects, values)
		}
	}
}

func (m *Model) runBatchSubjects(
	ctx context.Context,
	request pendingAction,
	subjects []action.Subject,
	values action.Values,
) batchActionResultMsg {
	descriptor := request.entry.Describe()
	result := batchActionResultMsg{
		request:   request,
		succeeded: 0,
		failed:    0,
		firstErr:  nil,
	}

	for _, subject := range subjects {
		if err := m.runOneBatchSubject(
			ctx,
			request.entry,
			descriptor.ID,
			subject,
			values,
		); err != nil {
			result.failed++

			if result.firstErr == nil {
				result.firstErr = err
			}

			continue
		}

		result.succeeded++
	}

	return result
}

func (m *Model) runOneBatchSubject(
	ctx context.Context,
	entry action.Entry,
	id action.ID,
	subject action.Subject,
	values action.Values,
) error {
	input, err := entry.BindAny(subject, values)
	if err != nil {
		return fmt.Errorf("bind %s: %w", id, err)
	}

	if _, err := action.RunAny(ctx, m.deps.Actions, action.Invocation{
		Action: id,
		At:     subject.At,
		Caller: action.Caller{Client: "", Pane: "", Session: "", Width: "", Height: ""},
		Input:  input,
	}); err != nil {
		return fmt.Errorf("run %s: %w", id, err)
	}

	return nil
}

func (m *Model) handleBatchActionResult(msg batchActionResultMsg) (tea.Model, tea.Cmd) {
	descriptor := msg.request.entry.Describe()

	m.clearAgentMarks()

	if msg.failed > 0 {
		m.setErrorStatusf(
			"%s: %d ok, %d failed (%v)",
			descriptor.Title,
			msg.succeeded,
			msg.failed,
			msg.firstErr,
		)
	} else {
		m.clearStatus()
	}

	cmd := m.refreshSessions()

	return m, cmd
}

func (m *Model) recordActionState(update func(*session.State)) {
	if err := m.updateState(m.operationContext(), update); err != nil {
		logTUIFailure(m.operationContext(), tuiOperationSaveState, err)
		m.setErrorStatusf("Failed to save state: %v", err)
	}
}

func logActionFailure(
	ctx context.Context,
	operation tuiLogOperation,
	code action.Code,
	err error,
	details func(*zerolog.Event),
) {
	switch {
	case outcomeLogged(err):
	case code == action.CodePartial:
		logTUIDegradation(ctx, operation, err, details)
	default:
		logTUIFailure(ctx, operation, err, details)
	}
}

func actionLogDetails(
	id action.ID,
	subject action.Subject,
	elapsed time.Duration,
) func(*zerolog.Event) {
	return func(event *zerolog.Event) {
		event.Str("action", string(id))

		if subject.At.Connection != "" {
			event.Str("connection_id", subject.At.Connection)
		}

		if len(subject.Sessions) > 0 {
			names := make([]string, 0, len(subject.Sessions))
			for _, target := range subject.Sessions {
				names = append(names, target.Name)
			}

			event.Strs("sessions", names)
		}

		if subject.Pane != "" {
			event.Str("pane_id", subject.Pane)
		}

		if subject.Task != "" {
			event.Str("task_id", subject.Task)
		}

		if elapsed > 0 {
			event.Int64("duration_ms", elapsed.Milliseconds())
		}
	}
}

func outcomeLogged(err error) bool {
	owner, ok := errors.AsType[interface {
		error
		OutcomeLogged() bool
	}](err)

	return ok && owner.OutcomeLogged()
}

func emptyParam() action.Param {
	var param action.Param

	return param
}

func (m *Model) hideDeletingSessions(targets []session.Session) {
	m.deletingSessions = append(m.deletingSessions, targets...)

	kept := 0

	for _, row := range m.filtered[:min(m.cursor, len(m.filtered))] {
		if !m.beingDeleted(row) {
			kept++
		}
	}

	m.refreshDisplaySessions()
	m.filterSessions()

	m.cursor = max(kept-1, 0)
	m.normalizeFilteredCursor()
}

func (m *Model) finishDeletingSessions(targets []session.Session, deleted bool) {
	for _, target := range targets {
		if deleted {
			m.sessions = slices.DeleteFunc(m.sessions, func(row session.Session) bool {
				return deletedBy(row, target)
			})
		}

		index := slices.IndexFunc(m.deletingSessions, func(pending session.Session) bool {
			return pending.HistoryIdentity() == target.HistoryIdentity()
		})
		if index >= 0 {
			m.deletingSessions = slices.Delete(m.deletingSessions, index, index+1)
		}
	}

	m.refreshDisplaySessions()
	m.filterSessions()
}

func (m *Model) beingDeleted(row session.Session) bool {
	return slices.ContainsFunc(m.deletingSessions, func(target session.Session) bool {
		return deletedBy(row, target)
	})
}

func deletedBy(row session.Session, target session.Session) bool {
	if row.HistoryIdentity() == target.HistoryIdentity() {
		return true
	}

	// Deleting a live session also removes its saved copy from the current snapshot.
	return !target.Saved() && row.Saved() && row.Name == target.Name &&
		action.LocationOf(row) == action.LocationOf(target)
}
