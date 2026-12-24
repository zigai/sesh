package tui

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/display"
	"github.com/zigai/sesh/internal/display/layout"
	"github.com/zigai/sesh/internal/tui/providers"
)

const (
	ghCommandBudget = 3 * time.Second
	ghWorkerLimit   = 6
	ghEntryTTL      = time.Minute
	ghFailureTTL    = 30 * time.Second
	ghOutputLimit   = 64 * 1024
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
	at  time.Time
	pr  layout.Cell
	ci  layout.Cell
	err error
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
	err error
}

type ghQuery func(context.Context, ghTarget, time.Time) (ghEntry, error)

type GHMetadataCache struct {
	ttl        time.Duration
	failureTTL time.Duration
	//exhaustruct:optional
	mu      sync.Mutex
	entries map[ghKey]ghEntry
}

type ghQueryResult struct {
	entry    ghEntry
	err      error
	ran      bool
	canceled bool
	observed bool
}

func NewGHMetadataCache(ttl time.Duration, failureTTL time.Duration) *GHMetadataCache {
	return &GHMetadataCache{
		ttl:        ttl,
		failureTTL: failureTTL,
		entries:    make(map[ghKey]ghEntry),
	}
}

func emptyGHEntry() ghEntry {
	var entry ghEntry

	return entry
}

func ghCell(text string, role string, state layout.State) layout.Cell {
	return layout.Cell{Text: text, Role: role, Variants: nil, State: state}
}

func (m *Model) SetGHCache(cache *GHMetadataCache) {
	m.ghCache = cache
}

func (m *Model) ghEnabled() bool {
	definition, _ := providers.DefinitionFor(providers.GH)

	return m.mode == modePopup &&
		agentSummariesEnabled(m.config, m.deps) &&
		m.activeRowFormatUsesAny(definition.Fields...)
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
	cache := m.ghCache

	return func() tea.Msg {
		if !m.lifecycle.BeginWorker() {
			return nil
		}
		defer m.lifecycle.EndWorker()

		entries, rows, outcome := scanGH(ctx, targets, previous, cache, time.Now())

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

type ghScanner struct {
	previous  map[ghKey]ghEntry
	cache     *GHMetadataCache
	now       time.Time
	available bool
	query     ghQuery
}

func scanGH(
	ctx context.Context,
	targets []ghTarget,
	previous map[ghKey]ghEntry,
	cache *GHMetadataCache,
	now time.Time,
) (map[ghKey]ghEntry, providers.Rows, ghScanOutcome) {
	ghPath, lookupErr := exec.LookPath("gh")

	return scanGHWithQuery(
		ctx,
		targets,
		previous,
		cache,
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
	cache *GHMetadataCache,
	now time.Time,
	available bool,
	query ghQuery,
) (map[ghKey]ghEntry, providers.Rows, ghScanOutcome) {
	scanner := ghScanner{
		previous:  previous,
		cache:     cache,
		now:       now,
		available: available,
		query:     query,
	}

	return scanner.scan(ctx, targets)
}

func (s ghScanner) scan(
	ctx context.Context,
	targets []ghTarget,
) (map[ghKey]ghEntry, providers.Rows, ghScanOutcome) {
	entries := make(map[ghKey]ghEntry)
	resolved := make(map[ghKey]ghEntry)
	failures := make(map[ghKey]error)
	seen := make(map[ghKey]bool)
	order := make([]ghKey, 0, len(targets))
	work := make([]ghTarget, 0, len(targets))

	for _, target := range targets {
		if !s.queryable(target) || seen[target.key] {
			continue
		}

		seen[target.key] = true
		order = append(order, target.key)

		fresh, ok := s.freshEntry(target.key)
		if !ok {
			work = append(work, target)

			continue
		}

		entries[target.key], resolved[target.key] = fresh, fresh
		if fresh.err != nil {
			failures[target.key] = fresh.err
		}
	}

	outcome := ghScanOutcome{queried: len(failures) > 0, failure: nil}

	batches := (len(work) + ghWorkerLimit - 1) / ghWorkerLimit
	scanCtx, cancel := context.WithTimeout(
		ctx,
		time.Duration(batches)*(ghCommandBudget+gitWaitDelay),
	)

	results := s.runQueries(ctx, scanCtx, work)

	cancel()

	for index, target := range work {
		key, result := target.key, results[index]

		stored, shown := s.settle(result, key)
		if stored {
			entries[key] = shown
		}

		resolved[key] = shown

		if result.observed {
			outcome.queried = true

			if result.err != nil {
				failures[key] = result.err
			}
		}
	}

	for _, key := range order {
		if err := failures[key]; err != nil {
			outcome.failure = err

			break
		}
	}

	return entries, s.rows(targets, resolved), outcome
}

func (s ghScanner) settle(result ghQueryResult, key ghKey) (bool, ghEntry) {
	stale, hasStale := s.staleEntry(key)

	switch {
	case result.ran && result.err == nil:
		s.cache.put(key, result.entry)

		return true, result.entry
	case result.ran && !result.canceled:
		failed := result.entry
		if hasStale {
			failed.pr, failed.ci = stale.pr, stale.ci
		}

		failed.err = result.err
		s.cache.put(key, failed)

		return true, failed
	case hasStale:
		return true, stale
	default:
		return false, ghEntry{
			at:  time.Time{},
			pr:  ghCell("", "", layout.StatePending),
			ci:  ghCell("", "", layout.StatePending),
			err: nil,
		}
	}
}

func (s ghScanner) runQueries(
	parent context.Context,
	ctx context.Context,
	work []ghTarget,
) []ghQueryResult {
	results := make([]ghQueryResult, len(work))
	jobs := make(chan int)

	var group sync.WaitGroup
	for range min(ghWorkerLimit, len(work)) {
		group.Go(func() {
			for index := range jobs {
				if ctx.Err() != nil {
					continue
				}

				entry, err := s.query(ctx, work[index], s.now)
				results[index] = ghQueryResult{
					entry:    entry,
					err:      err,
					ran:      true,
					canceled: ctx.Err() != nil && err != nil,
					observed: parent.Err() == nil,
				}
			}
		})
	}

	for index := range work {
		jobs <- index
	}

	close(jobs)
	group.Wait()

	return results
}

func (s ghScanner) rows(targets []ghTarget, resolved map[ghKey]ghEntry) providers.Rows {
	rows := make(providers.Rows, len(targets))

	for _, target := range targets {
		entry := ghEntry{
			at:  time.Time{},
			pr:  ghCell("", "", layout.StateAbsent),
			ci:  ghCell("", "", layout.StateAbsent),
			err: nil,
		}

		switch {
		case target.remote || !s.available || !target.hasRemote:
			entry.pr.State, entry.ci.State = layout.StateUnsupported, layout.StateUnsupported
		case s.queryable(target):
			entry = resolved[target.key]
		}

		rows[target.paneID] = map[string]layout.Cell{
			display.FieldAgentPR: entry.pr,
			display.FieldAgentCI: entry.ci,
		}
	}

	return rows
}

func (s ghScanner) queryable(target ghTarget) bool {
	return s.available &&
		!target.remote &&
		target.hasRemote &&
		target.key.repo != "" &&
		target.key.branch != "" &&
		target.directory != ""
}

func (s ghScanner) freshEntry(key ghKey) (ghEntry, bool) {
	ttl, failureTTL := ghEntryTTL, ghFailureTTL
	if s.cache != nil {
		ttl, failureTTL = s.cache.ttl, s.cache.failureTTL
	}

	if entry, ok := s.previous[key]; ok && ghEntryFresh(entry, s.now, ttl, failureTTL) {
		return entry, true
	}

	return s.cache.fresh(key, s.now)
}

func (s ghScanner) staleEntry(key ghKey) (ghEntry, bool) {
	var (
		newest ghEntry
		found  bool
	)

	for _, entry := range []ghEntry{s.previous[key], s.cache.get(key)} {
		if entry.at.IsZero() || entry.pr.State == layout.StatePending {
			continue
		}

		if !found || entry.at.After(newest.at) {
			newest, found = entry, true
		}
	}

	return newest, found
}

func ghEntryFresh(entry ghEntry, now time.Time, ttl time.Duration, failureTTL time.Duration) bool {
	if entry.err != nil {
		return now.Sub(entry.at) < failureTTL
	}

	return now.Sub(entry.at) < ttl
}

func (c *GHMetadataCache) fresh(key ghKey, now time.Time) (ghEntry, bool) {
	if c == nil {
		return emptyGHEntry(), false
	}

	entry := c.get(key)

	return entry, !entry.at.IsZero() && ghEntryFresh(entry, now, c.ttl, c.failureTTL)
}

func (c *GHMetadataCache) get(key ghKey) ghEntry {
	if c == nil {
		return emptyGHEntry()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return c.entries[key]
}

func (c *GHMetadataCache) put(key ghKey, entry ghEntry) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.entries[key] = entry
}

func queryGH(
	ctx context.Context,
	ghPath string,
	target ghTarget,
	now time.Time,
) (ghEntry, error) {
	entry := ghEntry{
		at:  now,
		pr:  ghCell("", "", layout.StateAbsent),
		ci:  ghCell("", "", layout.StateAbsent),
		err: nil,
	}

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
	command.Stdout = output

	if err := command.Run(); err != nil {
		entry.pr.State, entry.ci.State = layout.StatePending, layout.StatePending

		if commandCtx.Err() != nil {
			err = commandCtx.Err()
		}

		return entry, ghFailure(
			"gh_failed",
			target,
			&ghCommandError{err: err},
		)
	}

	var results []ghPullRequest
	if err := json.Unmarshal([]byte(output.String()), &results); err != nil {
		entry.pr.State, entry.ci.State = layout.StatePending, layout.StatePending

		return entry, ghFailure("gh_output_invalid", target, err)
	}

	if len(results) == 0 || results[0].Number <= 0 {
		return entry, nil
	}

	result := results[0]
	entry.pr = ghCell("#"+strconv.Itoa(result.Number), "", layout.StatePresent)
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
	return "gh pr list failed: " + e.err.Error()
}

func (e *ghCommandError) Unwrap() error {
	return e.err
}

func classifyGHChecks(checks []ghCheck) layout.Cell {
	if len(checks) == 0 {
		return ghCell("", "", layout.StateAbsent)
	}

	pending := false

	for _, check := range checks {
		if ghCheckFailed(check) {
			return ghCell("failing", "error", layout.StatePresent)
		}

		if ghCheckPending(check) {
			pending = true
		}
	}

	if pending {
		return ghCell("pending", "warn", layout.StatePresent)
	}

	return ghCell("passing", "success", layout.StatePresent)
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
