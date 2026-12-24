//go:build linux || darwin

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/action"
	"github.com/zigai/sesh/internal/task"
)

const (
	mergeRunVerb      = "merge-run"
	finishStderrLimit = 2048
)

var ErrPaneMissing = errors.New("the agent's pane is gone")

type TaskMergeRun struct {
	ExitCode *int
	Merged   task.Merged
	Finished bool
}

type stderrTail struct {
	data  []byte
	limit int
}

func (local *Local) mergeTask(
	ctx context.Context,
	_ action.Caller,
	input action.MergeTask,
) (action.StartedTaskMerge, error) {
	result := action.StartedTaskMerge{ID: input.Task}

	record, err := local.taskRecord(ctx, input.Task)
	if err != nil {
		return result, err
	}

	if record.Kind != task.KindProject {
		return result, action.Wrap(action.CodeInvalidArgument, task.ErrNotProjectTask)
	}

	return result, local.openTaskRunWindow(
		ctx,
		record,
		task.MergeAction,
		[]string{"task", mergeRunVerb, record.ID},
	)
}

// RunTaskMerge records the run on the task and finishes the task once its branch is on the base.
// From then on it ignores SIGHUP, since the finish closes the popup session it runs in.
func (local *Local) RunTaskMerge(
	ctx context.Context,
	id string,
	streams gotmux.Streams,
) (TaskMergeRun, error) {
	run := TaskMergeRun{ExitCode: nil, Merged: task.Merged{Branch: "", Base: ""}, Finished: false}

	service, err := local.taskService()
	if err != nil {
		return run, err
	}

	record, err := local.taskRecord(ctx, id)
	if err != nil {
		return run, err
	}

	started := task.Run{
		Action: task.MergeAction, Window: task.MergeAction, Status: task.RunRunning, ExitCode: 0,
		StartedAtUnix: time.Now().Unix(), FinishedAtUnix: 0,
	}
	if err := service.RecordRun(ctx, id, started); err != nil {
		return run, oops.In("app").With("operation", "record_task_merge").Wrap(err)
	}

	var mergeErr, finishErr error

	run.Merged, mergeErr = task.MergeBranch(
		ctx,
		record.Directory,
		record.Base,
		local.cfg.MergeCheckFor(record.Project),
		streams.Out,
	)
	exitCode := task.MergeExitCode(mergeErr)
	run.ExitCode = &exitCode

	if mergeErr == nil {
		_, _ = fmt.Fprintf(
			streams.Out,
			"· merged %s into %s; finishing the task\n",
			run.Merged.Branch,
			run.Merged.Base,
		)

		signal.Ignore(syscall.SIGHUP)

		// The finish removes the task with its runs, so the run stays running until it ends.
		if finishErr = local.finishInOwnSession(ctx, id, streams.Err); finishErr == nil {
			run.Finished = true

			return run, nil
		}
	}

	finished := started
	finished.Status, finished.ExitCode, finished.FinishedAtUnix = task.RunOK, exitCode, time.Now().
		Unix()

	if mergeErr != nil {
		finished.Status = task.RunFailed
	}

	if err := service.RecordRun(context.WithoutCancel(ctx), id, finished); err != nil {
		return run, errors.Join(
			mergeErr,
			finishErr,
			oops.In("app").With("operation", "record_task_merge").Wrap(err),
		)
	}

	if mergeErr != nil {
		return run, oops.In("app").With("operation", "merge_task").Wrap(mergeErr)
	}

	return run, oops.In("app").With("operation", "finish_merged_task").Wrap(finishErr)
}

func (t *stderrTail) Write(data []byte) (int, error) {
	written := len(data)
	if len(data) > t.limit {
		data = data[len(data)-t.limit:]
	}

	t.data = append(t.data, data...)
	if over := len(t.data) - t.limit; over > 0 {
		t.data = append(t.data[:0], t.data[over:]...)
	}

	return written, nil
}

func (t *stderrTail) String() string {
	return strings.TrimSpace(strings.ToValidUTF8(string(t.data), ""))
}

func (local *Local) finishInOwnSession(ctx context.Context, id string, report io.Writer) error {
	argv, err := local.seshCommand([]string{"task", "finish", id})
	if err != nil {
		return err
	}

	stderr := &stderrTail{data: nil, limit: finishStderrLimit}

	var processAttr syscall.SysProcAttr

	// Closing the popup hangs up its whole foreground job, tmux clients included; a finish in
	// that job would lose the reply to its own kill-session.
	processAttr.Setsid = true

	command := exec.CommandContext(context.WithoutCancel(ctx), argv[0], argv[1:]...)
	command.SysProcAttr = &processAttr
	command.Stderr = stderr

	if source := local.cfg.Source(); source.Path == "-" {
		command.Stdin = strings.NewReader(source.Input)
	}

	if err := command.Run(); err != nil {
		if tail := stderr.String(); tail != "" && report != nil {
			_, _ = fmt.Fprintln(report, tail)
		}

		return oops.In("app").
			Code("task_finish_failed").
			With("operation", "finish_task_session").
			Wrap(err)
	}

	return nil
}

func (local *Local) mergeAgentBranch(
	ctx context.Context,
	_ action.Caller,
	input action.MergeAgentBranch,
) (action.MergedAgentBranch, error) {
	result := action.MergedAgentBranch{Branch: "", Base: ""}

	panes, err := local.server.PanesWith(ctx, gotmux.QueryOptions{
		Filter: gotmux.Format("#{==:#{pane_id}," + input.Pane + "}"), ExtraFields: nil,
	})
	if err != nil {
		return result, oops.In("app").With("operation", "find_agent_pane").Wrap(err)
	}

	if len(panes) != 1 {
		return result, action.Wrap(action.CodeNotFound, ErrPaneMissing)
	}

	directory := panes[0].CurrentPath

	merged, err := task.MergeBranch(
		ctx,
		directory,
		"",
		local.cfg.MergeCheckFor(directory),
		io.Discard,
	)
	result.Branch, result.Base = merged.Branch, merged.Base

	if err != nil {
		return result, oops.In("app").With("operation", "merge_agent_branch").Wrap(err)
	}

	return result, nil
}

func (local *Local) openTaskRunWindow(
	ctx context.Context,
	record task.Record,
	name string,
	args []string,
) error {
	argv, err := local.seshCommand(args)
	if err != nil {
		return err
	}

	if source := local.cfg.Source(); source.Path == "-" {
		argv = append(
			[]string{
				"/bin/sh",
				"-c",
				`config=$1; shift; printf '%s' "$config" | "$@"`,
				"task-action",
				source.Input,
			},
			argv...,
		)
	}

	if local.usesNativePopupAttach(ctx) {
		if _, err := task.NewParkedPopups(local.server).OpenRunWindow(
			ctx,
			record,
			name,
			argv,
			taskRunWindowEnv(),
			gotmux.Size{Width: defaultPopupWidth, Height: defaultPopupHeight},
		); err != nil {
			return oops.In("app").With("operation", "open_task_run").Wrap(err)
		}

		return nil
	}

	popup, err := local.openPopupServer()
	if err != nil {
		return err
	}

	popupServer := task.NewPopupServer(popup)

	popupSession, err := popupServer.EnsureSession(ctx, local.cfg.Tasks, record,
		gotmux.Size{Width: defaultPopupWidth, Height: defaultPopupHeight})
	if err != nil {
		return oops.In("app").With("operation", "open_task_popup").Wrap(err)
	}

	if err := popupServer.OpenRunWindow(ctx, popupSession, record, name, argv); err != nil {
		return oops.In("app").With("operation", "open_task_run").Wrap(err)
	}

	return nil
}

func (local *Local) seshCommand(args []string) ([]string, error) {
	executable, err := seshExecutable()
	if err != nil {
		return nil, err
	}

	argv := append([]string{executable}, args...)
	argv = append(argv, "--socket", local.server.Endpoint().SocketPath)

	source := local.cfg.Source()
	if source.WithoutConfig {
		argv = append(argv, "--no-config")
	} else if source.Path != "" {
		argv = append(argv, "--config", source.Path)
	}

	return argv, nil
}

func taskRunWindowEnv() map[string]string {
	keys := []string{
		"HOME",
		"XDG_CONFIG_HOME",
		"XDG_DATA_HOME",
		"XDG_STATE_HOME",
		"XDG_CACHE_HOME",
		"TMPDIR",
	}
	env := make(map[string]string, len(keys))

	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			env[key] = value
		}
	}

	if len(env) == 0 {
		return nil
	}

	return env
}
