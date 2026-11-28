package tui

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/display"
	"github.com/zigai/sesh/internal/display/layout"
	"github.com/zigai/sesh/internal/tui/providers"
)

const (
	ghCommandBudget = 3 * time.Second
	ghScanBudget    = 5 * time.Second
	ghOutputLimit   = 64 * 1024
	ghStderrLimit   = 2048
)

type ghTickMsg struct{}

type ghResultMsg struct {
	request uint64
	entries map[ghKey]ghEntry
	rows    providers.Rows
	outcome ghScanOutcome
}

type ghScanOutcome struct {
	queried bool
	failure error
}

type ghKey struct {
	repo   string
	branch string
}

type ghEntry struct {
	at time.Time
	pr layout.Cell
	ci layout.Cell
}

type ghTarget struct {
	paneID    string
	key       ghKey
	directory string
	remote    bool
	hasRemote bool
}

type ghPullRequest struct {
	Number int       `json:"number"`
	Checks []ghCheck `json:"statusCheckRollup"`
}

type ghCheck struct {
	Conclusion string `json:"conclusion"`
	Status     string `json:"status"`
	State      string `json:"state"`
}

type ghCommandError struct {
	err    error
	detail string
}

type ghQuery func(context.Context, ghTarget, time.Time) (ghEntry, error)

func ghCell(text string, role string, state layout.State) layout.Cell {
	return layout.Cell{Text: text, Role: role, Variants: nil, State: state}
}

func (m *Model) ghEnabled() bool {
	definition, _ := providers.DefinitionFor(providers.GH)

	return agentSummariesEnabled(m.config, m.deps) &&
		m.sessionFormats.agentRowsUseAny(definition.Fields...)
}

func (m *Model) ghTickCommand() tea.Cmd {
	if !m.ghEnabled() || !m.providerRunner.ArmTick(providers.GH) {
		return nil
	}

	definition, _ := providers.DefinitionFor(providers.GH)

	return tea.Tick(definition.Cadence.Interval, func(time.Time) tea.Msg { return ghTickMsg{} })
}

func (m *Model) loadGHCommand() tea.Cmd {
	if !m.ghEnabled() || m.providerRunner.InFlight(providers.GH) {
		return m.ghTickCommand()
	}

	targets := m.ghTargets()
	if len(targets) == 0 {
		return m.ghTickCommand()
	}

	ctx, request, ok := m.providerRunner.Begin(m.operationContext(), providers.GH)
	if !ok {
		return m.ghTickCommand()
	}

	previous := m.ghEntries

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		entries, rows, outcome := scanGH(ctx, targets, previous, time.Now())

		return ghResultMsg{request: request, entries: entries, rows: rows, outcome: outcome}
	}
}

func (m *Model) handleGH(msg ghResultMsg) tea.Cmd {
	if msg.outcome.queried && m.ghEpisode.Observe(msg.outcome.failure) {
		logProviderEpisode(m.operationContext(), "gh", msg.outcome.failure)
	}

	if m.providerRunner.Complete(providers.GH, msg.request, msg.rows) {
		m.ghEntries = msg.entries
	}

	return m.ghTickCommand()
}

func (m *Model) ghTargets() []ghTarget {
	targets := make([]ghTarget, 0)

	for _, row := range m.displaySessions {
		for _, agent := range row.Agents {
			item, listed := m.inboxItems[inboxKey(agent.Host, agent.PaneID)]
			if agent.PaneID == "" ||
				(listed && (item.kind == inboxClosedRow || item.kind == inboxMoreRow)) {
				continue
			}

			targets = append(targets, ghTarget{
				paneID: agent.PaneID,
				key:    ghKey{repo: agent.GitRepo, branch: agent.GitBranch},
				directory: agentGitDirectory(
					agent,
				),
				remote:    remoteAgentRow(row, agent),
				hasRemote: agent.GitHasRemote,
			})
		}
	}

	return targets
}

func scanGH(
	ctx context.Context,
	targets []ghTarget,
	previous map[ghKey]ghEntry,
	now time.Time,
) (map[ghKey]ghEntry, providers.Rows, ghScanOutcome) {
	ghPath, lookupErr := exec.LookPath("gh")

	return scanGHWithQuery(
		ctx,
		targets,
		previous,
		now,
		lookupErr == nil,
		func(ctx context.Context, target ghTarget, at time.Time) (ghEntry, error) {
			return queryGH(ctx, ghPath, target, at)
		},
	)
}

func scanGHWithQuery(
	ctx context.Context,
	targets []ghTarget,
	previous map[ghKey]ghEntry,
	now time.Time,
	available bool,
	query ghQuery,
) (map[ghKey]ghEntry, providers.Rows, ghScanOutcome) {
	ctx, cancel := context.WithTimeout(ctx, ghScanBudget)
	defer cancel()

	entries := make(map[ghKey]ghEntry)
	rows := make(providers.Rows, len(targets))

	var outcome ghScanOutcome

	observed := func(ctx context.Context, target ghTarget, at time.Time) ghEntry {
		entry, err := query(ctx, target, at)
		if ctx.Err() == nil {
			outcome.queried = true
			if outcome.failure == nil {
				outcome.failure = err
			}
		}

		return entry
	}

	for _, target := range targets {
		entry, cacheable := ghEntryForTarget(
			ctx,
			target,
			entries,
			previous,
			now,
			available,
			observed,
		)
		if cacheable {
			entries[target.key] = entry
		}

		rows[target.paneID] = map[string]layout.Cell{
			display.FieldAgentPR: entry.pr,
			display.FieldAgentCI: entry.ci,
		}
	}

	return entries, rows, outcome
}

func ghEntryForTarget(
	ctx context.Context,
	target ghTarget,
	entries map[ghKey]ghEntry, previous map[ghKey]ghEntry,
	now time.Time,
	available bool,
	query func(context.Context, ghTarget, time.Time) ghEntry,
) (ghEntry, bool) {
	entry := ghEntry{
		at: time.Time{},
		pr: ghCell("", "", layout.Absent),
		ci: ghCell("", "", layout.Absent),
	}
	if target.remote || !available || !target.hasRemote {
		entry.pr.State, entry.ci.State = layout.Unsupported, layout.Unsupported
		return entry, false
	}

	if target.key.repo == "" || target.key.branch == "" || target.directory == "" {
		return entry, false
	}

	if ctx.Err() != nil {
		entry.pr.State, entry.ci.State = layout.Pending, layout.Pending
		return entry, false
	}

	if cached, ok := entries[target.key]; ok {
		return cached, true
	}

	if cached, ok := previous[target.key]; ok && now.Sub(cached.at) < time.Minute {
		return cached, true
	}

	entry = query(ctx, target, now)

	return entry, ctx.Err() == nil
}

func queryGH(
	ctx context.Context,
	ghPath string,
	target ghTarget,
	now time.Time,
) (ghEntry, error) {
	entry := ghEntry{at: now, pr: ghCell("", "", layout.Absent), ci: ghCell("", "", layout.Absent)}

	commandCtx, cancel := context.WithTimeout(ctx, ghCommandBudget)
	defer cancel()

	command := exec.CommandContext(
		commandCtx,
		ghPath,
		"pr",
		"list",
		"--head",
		target.key.branch,
		"--json",
		"number,statusCheckRollup",
		"--limit",
		"1",
	)
	command.Dir = target.directory

	command.Env = append(
		os.Environ(),
		"GH_PROMPT_DISABLED=1",
		"GIT_TERMINAL_PROMPT=0",
		"NO_COLOR=1",
	)
	command.WaitDelay = gitWaitDelay
	output := &boundedBuffer{data: nil, limit: ghOutputLimit}
	stderr := &boundedBuffer{data: nil, limit: ghStderrLimit}

	command.Stdout = output
	command.Stderr = stderr

	if err := command.Run(); err != nil {
		entry.pr.State, entry.ci.State = layout.Pending, layout.Pending

		if commandCtx.Err() != nil {
			err = commandCtx.Err()
		}

		return entry, ghFailure(
			"gh_failed",
			target,
			&ghCommandError{err: err, detail: lastLine(stderr.String())},
		)
	}

	var results []ghPullRequest
	if err := json.Unmarshal([]byte(output.String()), &results); err != nil {
		entry.pr.State, entry.ci.State = layout.Pending, layout.Pending

		return entry, ghFailure("gh_output_invalid", target, err)
	}

	if len(results) == 0 || results[0].Number <= 0 {
		return entry, nil
	}

	result := results[0]
	entry.pr = ghCell("#"+strconv.Itoa(result.Number), "", layout.Present)
	entry.ci = classifyGHChecks(result.Checks)

	return entry, nil
}

func ghFailure(code string, target ghTarget, err error) error {
	return oops.In("tui").
		Code(code).
		With("operation", "query_pull_request", "directory", target.directory).
		Wrap(err)
}

func (e *ghCommandError) Error() string {
	if e.detail == "" {
		return "gh pr list failed: " + e.err.Error()
	}

	return "gh pr list failed: " + e.detail
}

func (e *ghCommandError) Unwrap() error {
	return e.err
}

func lastLine(text string) string {
	line := ""

	for candidate := range strings.Lines(text) {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			line = trimmed
		}
	}

	return line
}

func classifyGHChecks(checks []ghCheck) layout.Cell {
	if len(checks) == 0 {
		return ghCell("", "", layout.Absent)
	}

	pending := false

	for _, check := range checks {
		if ghCheckFailed(check) {
			return ghCell("failing", "error", layout.Present)
		}

		if ghCheckPending(check) {
			pending = true
		}
	}

	if pending {
		return ghCell("pending", "warn", layout.Present)
	}

	return ghCell("passing", "success", layout.Present)
}

func ghCheckFailed(check ghCheck) bool {
	switch strings.ToUpper(check.State) {
	case "FAILURE", "ERROR":
		return true
	}

	switch strings.ToUpper(check.Conclusion) {
	case "FAILURE", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE":
		return true
	}

	return strings.HasPrefix(strings.ToUpper(check.Conclusion), "CANCEL")
}

func ghCheckPending(check ghCheck) bool {
	state := strings.ToUpper(check.State)
	if state == "SUCCESS" || state == "EXPECTED" {
		return false
	}

	return strings.ToUpper(check.Status) != "COMPLETED"
}
