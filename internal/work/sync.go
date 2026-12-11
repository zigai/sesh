package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/zigai/sesh/internal/git"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/task"
)

const (
	ghOutputLimit     = 1 << 20
	ghPRFields        = "number,state,url,isCrossRepository,closingIssuesReferences,createdAt,mergedAt,closedAt"
	finishedRetention = 90 * 24 * time.Hour
)

var (
	errGitHub     = errors.New("gh could not read pull requests")
	errPRMismatch = errors.New("gh reported another pull request")
)

// PRLookupLog logs when pull request refreshes through gh start failing, fail for another reason,
// or recover. A missing gh is recorded once as skipped.
type PRLookupLog struct {
	//exhaustruct:optional
	mu sync.Mutex
	//exhaustruct:optional
	episode logging.Episode
}

type refresh struct {
	directory string
	branch    string
	found     []PRLink
}

type ghPR struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	URL    string `json:"url"`
	Fork   bool   `json:"isCrossRepository"`
	Closes []struct {
		Number int `json:"number"`
	} `json:"closingIssuesReferences"`
	CreatedAt time.Time `json:"createdAt"`
	MergedAt  time.Time `json:"mergedAt"`
	ClosedAt  time.Time `json:"closedAt"`
}

type prLookups struct {
	ran bool
	err error
}

type cachedPRResult struct {
	pr  PRLink
	err error
}

type prFinder struct {
	defaultBranches map[string]string
	hasRemotes      map[string]bool
	branchPRs       map[string]cachedPRResult
	viewedPRs       map[string]cachedPRResult
}

// Sync refreshes the work store once and reports the pull request lookups to prLog, which keeps
// their failures out of the returned error.
func Sync(ctx context.Context, store Store, prLog *PRLookupLog) (bool, error) {
	changed, lookups, err := syncOnce(ctx, store)
	if lookups.ran {
		prLog.Observe(ctx, "work", lookups.err)
	}

	return changed, err
}

func SyncEvery(ctx context.Context, store Store, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	syncOnTicks(ctx, store, ticker.C)
}

func ViewPR(ctx context.Context, dir string, number int) (PRLink, error) {
	var viewed ghPR

	if err := runGH(
		ctx,
		dir,
		&viewed,
		"pr",
		"view",
		strconv.Itoa(number),
		"--json",
		ghPRFields,
	); err != nil {
		return noPR(), err
	}

	if viewed.Number != number {
		return noPR(), errors.Join(errGitHub, errPRMismatch)
	}

	return viewed.link(), nil
}

// Observe records the outcome of one round of pull request lookups.
func (l *PRLookupLog) Observe(ctx context.Context, component string, err error) {
	if ctx.Err() != nil {
		return
	}

	l.mu.Lock()
	changed := l.episode.Observe(err)
	l.mu.Unlock()

	if !changed {
		return
	}

	logger := zerolog.Ctx(ctx)

	switch {
	case err == nil:
		logger.Info().Str("component", component).Str("operation", "refresh_prs").
			Str("status", "recovered").Msg("pull request refresh recovered")
	case errors.Is(err, exec.ErrNotFound):
		logger.Info().Str("component", component).Str("operation", "refresh_prs").
			Str("status", "skipped").Str("reason", "gh_missing").
			Msg("gh is not installed, pull requests are not refreshed")
	default:
		logger.Warn().Str("component", component).Str("operation", "refresh_prs").
			Str("status", "degraded").Str("reason", "pr_refresh_failed").
			Func(logging.Cause(err)).Msg("pull request refresh through gh failed")
	}
}

func syncOnce(ctx context.Context, store Store) (bool, prLookups, error) {
	state, err := store.Load(ctx)
	if err != nil {
		return false, prLookups{ran: false, err: nil}, err
	}

	finder := newPRFinder()
	refreshed, lookups := refreshItems(ctx, state.Items, finder.find)

	now := time.Now()
	probe := State{Version: state.Version, LastID: state.LastID, Items: slices.Clone(state.Items)}
	wouldChange := probe.apply(refreshed, now)
	wouldChange = probe.Prune(now.Add(-finishedRetention)) || wouldChange

	if !wouldChange {
		return false, lookups, nil
	}

	changed := false

	_, err = store.Update(ctx, func(state *State) error {
		now := time.Now()
		changed = state.apply(refreshed, now)
		changed = state.Prune(now.Add(-finishedRetention)) || changed

		return nil
	})

	return changed, lookups, err
}

func refreshItems(
	ctx context.Context,
	items []Item,
	find func(context.Context, Item, string) ([]PRLink, error),
) (map[string]refresh, prLookups) {
	refreshed := make(map[string]refresh, len(items))
	dirGone := make(map[string]bool)
	dirBranch := make(map[string]string)
	ghWorks := true
	lookups := prLookups{ran: false, err: nil}

	for _, item := range items {
		if ctx.Err() != nil {
			break
		}

		if item.Finished() {
			continue
		}

		// A task finish removes the worktree before it retargets the item, and the item still
		// names a resumable conversation, so a missing directory only means nothing to refresh.
		gone, checked := dirGone[item.Directory]
		if !checked {
			_, err := os.Stat(item.Directory)
			gone = errors.Is(err, os.ErrNotExist)
			dirGone[item.Directory] = gone
		}

		if gone {
			continue
		}

		branch, haveBranch := dirBranch[item.Directory]
		if !haveBranch {
			branch = branchOf(ctx, item.Directory)
			dirBranch[item.Directory] = branch
		}

		update := refresh{
			directory: item.Directory,
			branch:    branch,
			found:     nil,
		}

		if ghWorks && !item.prsOwnedByTask() {
			var err error

			update.found, err = find(ctx, item, update.branch)
			ghWorks = !errors.Is(err, exec.ErrNotFound) && ctx.Err() == nil

			lookups.ran = true
			if lookups.err == nil {
				lookups.err = err
			}
		}

		refreshed[item.ID] = update
	}

	return refreshed, lookups
}

func syncOnTicks(ctx context.Context, store Store, ticks <-chan time.Time) {
	var (
		episode logging.Episode
		prLog   PRLookupLog
	)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}

		_, lookups, err := syncOnce(ctx, store)
		if ctx.Err() != nil {
			return
		}

		if lookups.ran {
			prLog.Observe(ctx, "work", lookups.err)
		}

		switch {
		case !episode.Observe(err):
		case err != nil:
			zerolog.Ctx(ctx).Warn().Str("component", "work").Str("operation", "sync_work").
				Str("status", "degraded").
				Str("reason", "work_sync_failed").
				Func(logging.Cause(err)).Msg("periodic work sync failed")
		default:
			zerolog.Ctx(ctx).Info().Str("component", "work").Str("operation", "sync_work").
				Str("status", "recovered").Msg("periodic work sync recovered")
		}
	}
}

func newPRFinder() *prFinder {
	return &prFinder{
		defaultBranches: make(map[string]string),
		hasRemotes:      make(map[string]bool),
		branchPRs:       make(map[string]cachedPRResult),
		viewedPRs:       make(map[string]cachedPRResult),
	}
}

func (f *prFinder) hasRemote(ctx context.Context, dir string) bool {
	if cached, ok := f.hasRemotes[dir]; ok {
		return cached
	}

	if loc, ok := git.Locate(dir); ok {
		if loc.CommonDir == "" {
			f.hasRemotes[dir] = false

			return false
		}

		if present, resolved := git.HasRemote(loc.CommonDir); resolved {
			f.hasRemotes[dir] = present

			return present
		}
	}

	out, err := git.Output(ctx, dir, "remote")
	present := err == nil && strings.TrimSpace(out) != ""
	f.hasRemotes[dir] = present

	return present
}

func (f *prFinder) defaultBranch(ctx context.Context, dir string) string {
	if branch, ok := f.defaultBranches[dir]; ok {
		return branch
	}

	branch := defaultBranch(ctx, dir)
	f.defaultBranches[dir] = branch

	return branch
}

func (f *prFinder) branchPR(ctx context.Context, dir string, branch string) (PRLink, error) {
	key := dir + "\x00" + branch
	if cached, ok := f.branchPRs[key]; ok {
		return cached.pr, cached.err
	}

	pr, err := branchPR(ctx, dir, branch)
	f.branchPRs[key] = cachedPRResult{pr: pr, err: err}

	return pr, err
}

func (f *prFinder) viewPR(ctx context.Context, dir string, number int) (PRLink, error) {
	key := dir + "\x00" + strconv.Itoa(number)
	if cached, ok := f.viewedPRs[key]; ok {
		return cached.pr, cached.err
	}

	pr, err := ViewPR(ctx, dir, number)
	f.viewedPRs[key] = cachedPRResult{pr: pr, err: err}

	return pr, err
}

func (f *prFinder) find(ctx context.Context, item Item, branch string) ([]PRLink, error) {
	var found []PRLink

	if branch != "" && f.hasRemote(ctx, item.Directory) &&
		!isDefaultBranch(branch, f.defaultBranch(ctx, item.Directory)) {
		pr, err := f.branchPR(ctx, item.Directory, branch)
		if err != nil {
			return nil, err
		}

		if pr.Number != 0 {
			found = append(found, pr)
		}
	}

	for _, linked := range item.Linked() {
		if linked.Ended() ||
			slices.ContainsFunc(found, func(pr PRLink) bool { return pr.Number == linked.Number }) {
			continue
		}

		pr, err := f.viewPR(ctx, item.Directory, linked.Number)
		if err != nil {
			return nil, err
		}

		found = append(found, pr)
	}

	return found, nil
}

func isDefaultBranch(branch string, configured string) bool {
	if configured != "" {
		return branch == configured
	}

	return branch == "main" || branch == "master"
}

func (s *State) apply(refreshed map[string]refresh, now time.Time) bool {
	changed := false
	kept := s.Items[:0]

	for _, item := range s.Items {
		update, found := refreshed[item.ID]
		if !found || update.directory != item.Directory {
			kept = append(kept, item)

			continue
		}

		before := item
		item.Branch = update.branch
		item = item.withFound(update.found, now)

		changed = changed || !same(item, before)
		kept = append(kept, item)
	}

	s.Items = kept

	return changed
}

func (i Item) withFound(found []PRLink, now time.Time) Item {
	if i.prsOwnedByTask() {
		return i
	}

	for _, pr := range found {
		if i.knows(pr.Number) || i.openDuringConversation(pr) {
			i = i.withPR(pr)
		}
	}

	if !i.Pinned() && !i.Finished() && i.endedByPRs() {
		i.FinishedAtUnix, i.FinishedBy = now.Unix(), FinishedByPR
	}

	return i
}

func (i Item) knows(number int) bool {
	return slices.ContainsFunc(i.PRs, func(linked PRLink) bool { return linked.Number == number })
}

func (i Item) prsOwnedByTask() bool {
	return i.Task != ""
}

func (i Item) openDuringConversation(pr PRLink) bool {
	if i.TurnAtUnix != 0 && pr.CreatedAtUnix > i.TurnAtUnix {
		return false
	}

	return !pr.Ended() || pr.EndedAtUnix >= i.CreatedAtUnix
}

func (i Item) endedByPRs() bool {
	if !i.PRsEnded() {
		return false
	}

	var latest int64
	for _, pr := range i.Linked() {
		latest = max(latest, pr.EndedAtUnix)
	}

	return latest >= i.CreatedAtUnix && latest >= i.PromptAtUnix && latest >= i.ReopenedAtUnix
}

func (i Item) withPR(pr PRLink) Item {
	i.PRs = slices.Clone(i.PRs)

	index := slices.IndexFunc(i.PRs, func(linked PRLink) bool { return linked.Number == pr.Number })
	if index < 0 {
		pr.Source = LinkBranch
		i.PRs = append(i.PRs, pr)

		return i
	}

	pr.Source = i.PRs[index].Source
	i.PRs[index] = pr

	return i
}

func branchOf(ctx context.Context, dir string) string {
	if loc, ok := git.Locate(dir); ok {
		if loc.GitDir == "" {
			return ""
		}

		if branch, _, resolved := git.HeadBranch(loc.GitDir); resolved {
			return branch
		}
	}

	branch, err := git.Output(ctx, dir, "branch", "--show-current")
	if err != nil {
		return ""
	}

	return strings.TrimSpace(branch)
}

func projectOf(ctx context.Context, dir string) string {
	if loc, ok := git.Locate(dir); ok {
		if loc.CommonDir == "" {
			return ""
		}

		if filepath.Base(loc.CommonDir) == ".git" {
			return filepath.Dir(loc.CommonDir)
		}

		return loc.Worktree
	}

	// A linked worktree shares the main checkout's common dir.
	common, err := git.Output(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return ""
	}

	if common = strings.TrimSpace(common); filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}

	top, err := git.Output(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}

	return strings.TrimSpace(top)
}

func defaultBranch(ctx context.Context, dir string) string {
	if loc, ok := git.Locate(dir); ok {
		if loc.GitDir == "" {
			return ""
		}

		if branch, resolved := git.DefaultOriginBranch(loc.GitDir, loc.CommonDir); resolved {
			return branch
		}
	}

	head, err := git.Output(
		ctx,
		dir,
		"symbolic-ref",
		"--quiet",
		"--short",
		"refs/remotes/origin/HEAD",
	)
	if err != nil {
		return ""
	}

	_, branch, _ := strings.Cut(strings.TrimSpace(head), "/")

	return branch
}

func branchPR(ctx context.Context, dir string, branch string) (PRLink, error) {
	var listed []ghPR

	if err := runGH(
		ctx,
		dir,
		&listed,
		"pr",
		"list",
		"--head",
		branch,
		"--state",
		"all",
		"--json",
		ghPRFields,
	); err != nil {
		return noPR(), err
	}

	for _, pr := range listed {
		if !pr.Fork && pr.Number > 0 {
			return pr.link(), nil
		}
	}

	return noPR(), nil
}

func (pr ghPR) link() PRLink {
	issues := make([]int, 0, len(pr.Closes))
	for _, closes := range pr.Closes {
		issues = append(issues, closes.Number)
	}

	slices.Sort(issues)

	link := PRLink{
		Number:        pr.Number,
		State:         task.PRState(strings.ToLower(pr.State)),
		URL:           pr.URL,
		Issues:        issues,
		Source:        "",
		CreatedAtUnix: unixOrZero(pr.CreatedAt),
		EndedAtUnix:   0,
	}

	switch link.State {
	case task.PRMerged:
		link.EndedAtUnix = unixOrZero(pr.MergedAt)
	case task.PRClosed:
		link.EndedAtUnix = unixOrZero(pr.ClosedAt)
	case task.PROpen:
	}

	return link
}

func unixOrZero(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}

	return at.Unix()
}

func noPR() PRLink {
	return PRLink{
		Number:        0,
		State:         "",
		URL:           "",
		Issues:        []int{},
		Source:        "",
		CreatedAtUnix: 0,
		EndedAtUnix:   0,
	}
}

func runGH(ctx context.Context, dir string, decoded any, args ...string) error {
	ghPath, err := exec.LookPath("gh")
	if err != nil {
		return errors.Join(errGitHub, err)
	}

	command := exec.CommandContext(ctx, ghPath, args...)
	command.Dir = dir
	command.WaitDelay = git.WaitDelay

	command.Env = append(
		os.Environ(),
		"GH_PROMPT_DISABLED=1",
		"GIT_TERMINAL_PROMPT=0",
		"NO_COLOR=1",
	)

	output := git.NewLimitedBuffer(ghOutputLimit)

	command.Stdout = output
	if err := command.Run(); err != nil {
		return errors.Join(errGitHub, err)
	}

	if err := json.Unmarshal(output.Bytes(), decoded); err != nil {
		return errors.Join(errGitHub, fmt.Errorf("decode gh output: %w", err))
	}

	return nil
}
