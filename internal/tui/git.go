package tui

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/git"
)

const (
	gitCommandTimeout = 5 * time.Second
	gitProcessLimit   = 8
	gitOutputLimit    = 64 * 1024
	gitWaitDelay      = 50 * time.Millisecond
)

type agentGitCacheEntry struct {
	GitBranch        string `json:"gitBranch"`
	Worktree         string `json:"worktree"`
	GitRepo          string `json:"gitRepo"`
	GitHasRemote     bool   `json:"gitHasRemote"`
	GitChanges       string `json:"gitChanges"`
	LinkedWorktree   bool   `json:"linkedWorktree"`
	GitAhead         int    `json:"gitAhead"`
	GitBehind        int    `json:"gitBehind"`
	GitTrackingKnown bool   `json:"gitTrackingKnown"`
	GitStash         int    `json:"gitStash"`
	GitConflicts     int    `json:"gitConflicts"`
	GitDirty         bool   `json:"gitDirty"`
	GitUnmerged      int    `json:"gitUnmerged"`
}

type gitTracking struct {
	ahead  int
	behind int
	known  bool
}

type gitStatus struct {
	branch    string
	tracking  gitTracking
	dirty     bool
	hasHead   bool
	conflicts int
}

type gitStatusDetail struct {
	status       gitStatus
	headOID      string
	trackedDirty bool
}

type gitLocation struct {
	worktree  string
	gitDir    string
	commonDir string
}

type gitWorktreeState struct {
	status    gitStatus
	changes   string
	hasRemote bool
	stash     int
	unmerged  int
}

type gitScanner func(ctx context.Context, directories []string) (map[string]agentGitCacheEntry, []string, error)

type cachedGitMetadata struct {
	entry     agentGitCacheEntry
	scannedAt time.Time
}

type GitMetadataCache struct {
	ttl time.Duration
	//exhaustruct:optional
	mu      sync.Mutex
	entries map[string]cachedGitMetadata
}

type gitRunner struct {
	slots chan struct{}
}

type boundedBuffer struct {
	data  []byte
	limit int
}

func NewGitMetadataCache(ttl time.Duration) *GitMetadataCache {
	return &GitMetadataCache{
		ttl:     ttl,
		entries: make(map[string]cachedGitMetadata),
	}
}

func (c *GitMetadataCache) Invalidate(directories []string) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(directories) == 0 {
		clear(c.entries)

		return
	}

	for _, dir := range directories {
		delete(c.entries, dir)
	}
}

func (c *GitMetadataCache) scan(
	ctx context.Context,
	directories []string,
) (map[string]agentGitCacheEntry, []string, error) {
	directories = absoluteDirectories(directories)
	if len(directories) == 0 {
		return map[string]agentGitCacheEntry{}, nil, nil
	}

	now := time.Now()
	result := make(map[string]agentGitCacheEntry, len(directories))
	stale := make([]string, 0, len(directories))

	c.mu.Lock()
	for _, dir := range directories {
		if cached, ok := c.entries[dir]; ok && now.Sub(cached.scannedAt) < c.ttl {
			result[dir] = cached.entry
		} else {
			stale = append(stale, dir)
		}
	}
	c.mu.Unlock()

	if len(stale) == 0 {
		return result, nil, nil
	}

	scanned, incomplete, err := scanGitMetadata(ctx, stale)
	scannedAt := time.Now()

	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]cachedGitMetadata, len(scanned))
	}

	for dir, entry := range scanned {
		result[dir] = entry
		if !slices.Contains(incomplete, dir) {
			c.entries[dir] = cachedGitMetadata{entry: entry, scannedAt: scannedAt}
		}
	}
	c.mu.Unlock()

	return result, incomplete, err
}

func (b *boundedBuffer) Write(data []byte) (int, error) {
	if remaining := b.limit - len(b.data); remaining > 0 {
		b.data = append(b.data, data[:min(len(data), remaining)]...)
	}

	return len(data), nil
}

func (b *boundedBuffer) String() string {
	return string(b.data)
}

func scanGitMetadata(
	ctx context.Context,
	directories []string,
) (map[string]agentGitCacheEntry, []string, error) {
	runner := gitRunner{slots: make(chan struct{}, gitProcessLimit)}

	directories = absoluteDirectories(directories)
	locations := make([]gitLocation, len(directories))
	failures := make([]error, len(directories))

	var group sync.WaitGroup
	for index, directory := range directories {
		group.Go(func() { locations[index], failures[index] = runner.locate(ctx, directory) })
	}

	group.Wait()

	worktrees := make([]string, 0, len(locations))
	gitDirs := make(map[string]string, len(locations))
	commonDirs := make(map[string]string, len(locations))

	for _, location := range locations {
		if location.worktree != "" {
			worktrees = append(worktrees, location.worktree)
			gitDirs[location.worktree] = location.gitDir
			commonDirs[location.worktree] = location.commonDir
		}
	}

	slices.Sort(worktrees)
	worktrees = slices.Compact(worktrees)
	states := make([]gitWorktreeState, len(worktrees))
	stateFailures := make([]error, len(worktrees))

	for index, worktree := range worktrees {
		gitDir := gitDirs[worktree]
		commonDir := commonDirs[worktree]

		group.Go(
			func() {
				states[index], stateFailures[index] = runner.readWorktree(
					ctx,
					worktree,
					gitDir,
					commonDir,
				)
			},
		)
	}

	group.Wait()

	entries := make(map[string]agentGitCacheEntry, len(directories))
	incomplete := make([]string, 0)

	var cause error

	for index, directory := range directories {
		failure := failures[index]

		if location := locations[index]; location.worktree != "" {
			worktree, _ := slices.BinarySearch(worktrees, location.worktree)
			failure = firstError(failure, stateFailures[worktree])
			entries[directory] = location.entry(states[worktree])
		} else if failure == nil {
			entries[directory] = emptyAgentGitCacheEntry()
		}

		if failure != nil {
			incomplete = append(incomplete, directory)
			cause = firstError(cause, failure)
		}
	}

	if cause != nil {
		return entries, incomplete, oops.In("tui").Code("git_scan_failed").
			With("operation", "scan_git_metadata", "directories", incomplete).Wrap(cause)
	}

	return entries, nil, nil
}

func absoluteDirectories(directories []string) []string {
	absolute := make([]string, 0, len(directories))
	for _, directory := range directories {
		if filepath.IsAbs(directory) {
			absolute = append(absolute, directory)
		}
	}

	slices.Sort(absolute)

	return slices.Compact(absolute)
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

func (location gitLocation) entry(state gitWorktreeState) agentGitCacheEntry {
	return agentGitCacheEntry{
		GitBranch:        state.status.branch,
		Worktree:         location.worktree,
		GitRepo:          location.commonDir,
		GitHasRemote:     state.hasRemote,
		LinkedWorktree:   location.gitDir != location.commonDir,
		GitChanges:       state.changes,
		GitAhead:         state.status.tracking.ahead,
		GitBehind:        state.status.tracking.behind,
		GitTrackingKnown: state.status.tracking.known,
		GitStash:         state.stash,
		GitConflicts:     state.status.conflicts,
		GitDirty:         state.status.dirty,
		GitUnmerged:      state.unmerged,
	}
}

func (r gitRunner) locate(ctx context.Context, directory string) (gitLocation, error) {
	if ctx.Err() != nil {
		return gitLocation{}, oops.With("command", "rev-parse").Wrap(ctx.Err())
	}

	if loc, ok := git.Locate(directory); ok && loc.Worktree != "" {
		return gitLocation{
			worktree:  loc.Worktree,
			gitDir:    loc.GitDir,
			commonDir: loc.CommonDir,
		}, nil
	}

	output, ok, err := r.output(
		ctx,
		directory,
		"rev-parse",
		"--path-format=absolute",
		"--show-toplevel",
		"--git-dir",
		"--git-common-dir",
	)

	paths := strings.Split(output, "\n")
	if !ok || len(paths) != 3 {
		var location gitLocation

		return location, err
	}

	return gitLocation{worktree: paths[0], gitDir: paths[1], commonDir: paths[2]}, nil
}

func (r gitRunner) readWorktree(
	ctx context.Context,
	worktree string,
	gitDir string,
	commonDir string,
) (gitWorktreeState, error) {
	var (
		state    gitWorktreeState
		detail   gitStatusDetail
		failures [5]error
		group    sync.WaitGroup
	)

	group.Go(func() {
		detail, failures[0] = r.statusDetail(ctx, worktree)
		state.status = detail.status
	})

	loc := git.Location{Worktree: worktree, GitDir: gitDir, CommonDir: commonDir}

	if ctx.Err() == nil {
		if present, ok := loc.LookupRemote(); ok {
			state.hasRemote = present
		} else {
			group.Go(func() { state.hasRemote, failures[2] = r.hasRemote(ctx, worktree) })
		}
	} else {
		failures[2] = oops.With("command", "remote").Wrap(ctx.Err())
	}

	if hasStashFile(commonDir) {
		group.Go(func() { state.stash, failures[3] = r.stashCount(ctx, worktree) })
	}

	group.Wait()

	var follow sync.WaitGroup

	switch {
	case detail.trackedDirty && state.status.hasHead:
		follow.Go(func() { state.changes, failures[1] = r.changes(ctx, worktree) })
	case state.status.hasHead:
		state.changes = "+0 -0"
	}

	if state.hasRemote && needsUnmergedQuery(gitDir, commonDir, detail.headOID) {
		follow.Go(func() { state.unmerged, failures[4] = r.unmerged(ctx, worktree) })
	}

	follow.Wait()

	return state, firstError(failures[:]...)
}

func needsUnmergedQuery(gitDir string, commonDir string, headOID string) bool {
	if headOID == "" {
		return true
	}

	loc := git.Location{Worktree: "", GitDir: gitDir, CommonDir: commonDir}

	if originOID, ok := loc.ResolveRefOID("refs/remotes/origin/HEAD"); ok {
		return originOID != headOID
	}

	if defBranch, ok := loc.DefaultOriginBranch(); ok && defBranch == "" {
		return false
	}

	return true
}

func hasStashFile(commonDir string) bool {
	if commonDir == "" {
		return true
	}

	if _, err := os.Stat(filepath.Join(commonDir, "refs", "stash")); err == nil {
		return true
	}

	_, err := os.Stat(filepath.Join(commonDir, "logs", "refs", "stash"))

	return err == nil
}

func (r gitRunner) statusDetail(ctx context.Context, worktree string) (gitStatusDetail, error) {
	output, ok, err := r.output(
		ctx,
		worktree,
		"status",
		"--porcelain=v2",
		"--branch",
		"--untracked-files=normal",
	)
	if !ok {
		var detail gitStatusDetail

		return detail, err
	}

	return parseGitStatusDetail(output), nil
}

func parseGitStatus(output string) gitStatus {
	return parseGitStatusDetail(output).status
}

func parseGitStatusDetail(output string) gitStatusDetail {
	var detail gitStatusDetail

	for line := range strings.SplitSeq(output, "\n") {
		if header, isHeader := strings.CutPrefix(line, "# "); isHeader {
			applyGitStatusHeader(&detail, header)

			continue
		}

		applyGitStatusEntry(&detail, line)
	}

	return detail
}

func applyGitStatusHeader(detail *gitStatusDetail, header string) {
	key, value, _ := strings.Cut(header, " ")
	switch key {
	case "branch.oid":
		if value != "" && value != "(initial)" {
			detail.status.hasHead = true
			detail.headOID = value
		}
	case "branch.head":
		if value != "(detached)" {
			detail.status.branch = value
		}
	case "branch.ab":
		detail.status.tracking = parseGitAheadBehind(value)
	}
}

func applyGitStatusEntry(detail *gitStatusDetail, line string) {
	if line == "" {
		return
	}

	detail.status.dirty = true
	if !strings.HasPrefix(line, "? ") && !strings.HasPrefix(line, "! ") {
		detail.trackedDirty = true
	}

	if strings.HasPrefix(line, "u ") {
		detail.status.conflicts++
	}
}

func parseGitAheadBehind(value string) gitTracking {
	aheadText, behindText, found := strings.Cut(value, " ")
	ahead, aheadErr := strconv.Atoi(strings.TrimPrefix(aheadText, "+"))

	behind, behindErr := strconv.Atoi(strings.TrimPrefix(behindText, "-"))
	if !found || aheadErr != nil || behindErr != nil || ahead < 0 || behind < 0 {
		var tracking gitTracking

		return tracking
	}

	return gitTracking{ahead: ahead, behind: behind, known: true}
}

func (r gitRunner) changes(ctx context.Context, worktree string) (string, error) {
	output, ok, err := r.output(
		ctx,
		worktree,
		"diff",
		"--no-ext-diff",
		"--no-textconv",
		"--shortstat",
		"HEAD",
		"--",
	)
	if !ok {
		return "", err
	}

	return formatGitChanges(output), nil
}

func (r gitRunner) hasRemote(ctx context.Context, worktree string) (bool, error) {
	output, ok, err := r.output(ctx, worktree, "remote")

	return ok && output != "", err
}

func (r gitRunner) stashCount(ctx context.Context, worktree string) (int, error) {
	output, ok, err := r.output(ctx, worktree, "stash", "list", "--format=%gd")
	if !ok || output == "" {
		return 0, err
	}

	return strings.Count(output, "\n") + 1, nil
}

func (r gitRunner) unmerged(ctx context.Context, worktree string) (int, error) {
	output, ok, err := r.output(
		ctx,
		worktree,
		"rev-list",
		"--count",
		"refs/remotes/origin/HEAD..HEAD",
		"--",
	)

	count, parseErr := strconv.Atoi(output)
	if !ok || parseErr != nil || count < 0 {
		return 0, err
	}

	return count, nil
}

func formatGitChanges(output string) string {
	diff, ok := git.ParseShortStat(output)
	if !ok {
		return ""
	}

	return "+" + strconv.Itoa(diff.Added) + " -" + strconv.Itoa(diff.Deleted)
}

func (r gitRunner) output(
	ctx context.Context,
	directory string,
	args ...string,
) (string, bool, error) {
	if ctx.Err() != nil {
		return "", false, oops.With("command", args[0]).Wrap(ctx.Err())
	}

	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		return "", false, oops.With("command", args[0]).Wrap(ctx.Err())
	}

	defer func() { <-r.slots }()

	commandCtx, cancel := context.WithTimeout(ctx, gitCommandTimeout)
	defer cancel()

	command := exec.CommandContext(commandCtx, "git", args...)
	command.Dir = directory

	for _, variable := range os.Environ() {
		if !strings.HasPrefix(variable, "GIT_") {
			command.Env = append(command.Env, variable)
		}
	}

	command.Env = append(command.Env, "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	command.WaitDelay = gitWaitDelay

	output := &boundedBuffer{data: nil, limit: gitOutputLimit}
	command.Stdout = output

	if err := command.Run(); err != nil {
		if commandCtx.Err() != nil {
			return "", false, oops.With("command", args[0]).Wrap(commandCtx.Err())
		}

		if expectedGitFailure(err) {
			return "", false, nil
		}

		return "", false, oops.In("tui").
			Code("git_failed").
			With("command", args[0], "directory", directory).
			Wrap(err)
	}

	return strings.TrimSpace(output.String()), true, nil
}

func expectedGitFailure(err error) bool {
	if _, exited := errors.AsType[*exec.ExitError](err); exited {
		return true
	}

	pathErr, ok := errors.AsType[*fs.PathError](err)

	return ok && pathErr.Op == "chdir" && errors.Is(pathErr.Err, fs.ErrNotExist)
}

func emptyAgentGitCacheEntry() agentGitCacheEntry {
	var entry agentGitCacheEntry

	return entry
}
