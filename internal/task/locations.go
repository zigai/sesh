package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/zigai/sesh/internal/git"
	"github.com/zigai/sesh/internal/project"
)

const (
	WhereNew      Where = "new"
	WhereBranch   Where = "branch"
	WhereWorktree Where = "worktree"
	WhereMain     Where = "main"

	maxSlugRunes = 48
)

var ErrLocationUnavailable = errors.New("that checkout or branch is no longer free in this project")

type Where string

type Location struct {
	Where Where
	// Branch is the branch checked out there, the branch a new worktree checks out, or the base a
	// new branch starts from.
	Branch    string
	Remote    string
	Directory string
	Task      string
	TaskTitle string
}

type Request struct {
	Harness  string
	Title    string
	Location Location
	Layout   string
}

type Offer struct {
	Harnesses  []Harness
	Project    string
	Locations  []Location
	Current    int
	NextNumber int
	Branches   []string
	Refs       map[string]Ref
	Starts     map[string]string
}

type Ref struct {
	TimeUnix int64
	Subject  string
	Ahead    int
	Behind   int
}

type remoteBranch struct {
	remote string
	name   string
}

type refLine struct {
	committed   string
	aheadBehind string
	subject     string
}

type worktree struct {
	directory string
	branch    string
	prunable  bool
}

type branches struct {
	local  []string
	remote []remoteBranch
	refs   map[string]Ref
	starts map[string]string
}

func (s *Service) Offer(ctx context.Context, place Place, describe bool) (Offer, error) {
	ledger, err := s.store.Load(ctx)
	if err != nil {
		return emptyOffer(), taskError("offer_task", err)
	}

	root, err := s.gitProjectRoot(ctx, place)
	if err != nil {
		return emptyOffer(), taskError("offer_task", err)
	}

	state := ledger.Project(root)
	offer := emptyOffer()
	offer.Harnesses = Harnesses(s.cfg, exec.LookPath)
	offer.Project = root

	if root == "" {
		return offer, nil
	}

	p, err := s.catalog.Resolve(ctx, root)
	if err != nil {
		return offer, taskError("offer_task", err)
	}

	var known branches

	offer.Locations, known, err = s.locations(ctx, p, ledger, place.Dir, describe)
	if err != nil {
		return offer, taskError("offer_task", err)
	}

	offer.Branches, offer.Refs, offer.Starts = known.local, known.refs, known.starts

	offer.Current = currentCheckout(offer.Locations, place.Dir)

	if len(offer.Locations) > 0 && offer.Locations[0].Where == WhereNew {
		offer.NextNumber, _, err = s.freeNumber(
			p,
			offer.Locations[0].Branch,
			state.LastNumber,
			known.local,
		)
		if err != nil {
			return offer, taskError("offer_task", err)
		}
	}

	return offer, nil
}

func (s *Service) locations(
	ctx context.Context,
	p project.Project,
	ledger Ledger,
	dir string,
	describe bool,
) ([]Location, branches, error) {
	if p.Kind != project.KindGit {
		id, title := taskIn(ledger, p.Root)

		return []Location{
			{
				Where:     WhereMain,
				Branch:    "",
				Remote:    "",
				Directory: p.Root,
				Task:      id,
				TaskTitle: title,
			},
		}, noBranches(), nil
	}

	base, err := defaultBranch(ctx, p.Root)
	if err != nil {
		return nil, noBranches(), err
	}

	worktrees, err := listWorktrees(ctx, p.Root)
	if err != nil {
		return nil, noBranches(), err
	}

	known, err := listBranches(ctx, p.Root, base, describe)
	if err != nil {
		return nil, noBranches(), err
	}

	existing := checkouts(p.Root, worktrees, ledger)
	bases := []string{base}

	checkedOut := make([]string, 0, len(worktrees))
	for _, tree := range worktrees {
		checkedOut = append(checkedOut, tree.branch)
	}

	if index := innermostCheckout(
		existing,
		dir,
	); index >= 0 && existing[index].Branch != "" &&
		existing[index].Branch != base {
		bases = append(bases, existing[index].Branch)
	}

	locations := make([]Location, 0, len(bases)+len(existing)+len(known.local)*2+len(known.remote))

	for _, branch := range bases {
		locations = append(locations, newWorktreeFrom(branch))
	}

	locations = append(locations, existing...)
	locations = append(locations, branchLocations(known, checkedOut, bases)...)

	if describe {
		known.starts, err = startPoints(ctx, p.Root, locations)
		if err != nil {
			return nil, noBranches(), err
		}
	}

	return locations, known, nil
}

func (s *Service) offered(
	ctx context.Context,
	p project.Project,
	requested Location,
) (Location, []string, error) {
	ledger, err := s.store.Load(ctx)
	if err != nil {
		return emptyLocation(), nil, err
	}

	locations, known, err := s.locations(ctx, p, ledger, "", false)
	if err != nil {
		return emptyLocation(), nil, err
	}

	index := slices.IndexFunc(
		locations,
		func(l Location) bool { return l.Task == "" && l.matches(requested) },
	)
	if index < 0 {
		return emptyLocation(), nil, ErrLocationUnavailable
	}

	return locations[index], known.local, nil
}

func (l Location) createsWorktree() bool {
	return l.Where == WhereNew || l.Where == WhereBranch
}

func (l Location) createsBranch() bool {
	// A branch only a remote has gets a local branch tracking it.
	return l.Where == WhereNew || l.Remote != ""
}

func (l Location) matches(requested Location) bool {
	if l.Where != requested.Where {
		return false
	}

	switch l.Where {
	case WhereNew:
		return requested.Branch == "" || l.Branch == requested.Branch
	case WhereBranch:
		return l.Branch == requested.Branch && l.Remote == requested.Remote
	case WhereWorktree:
		return sameDirectory(l.Directory, requested.Directory)
	case WhereMain:
		return requested.Directory == "" || sameDirectory(l.Directory, requested.Directory)
	default:
		return false
	}
}

func NewBranch(title string, base string, number int, taken []string) string {
	name := taskBranch(base, number)
	if slug := slug(title); slug != "" {
		name = branchPrefix + slug
	}

	// git stores refs as paths, so a branch cannot sit inside or above another one. A suffix on the
	// leaf cannot free wt/main/1 while wt/main exists, so it goes on the first segment; each taken
	// ref then blocks at most one candidate, which bounds the search.
	first, rest, nested := strings.Cut(strings.TrimPrefix(name, branchPrefix), "/")
	if nested {
		rest = "/" + rest
	}

	blocked := func(ref string) bool {
		return slices.ContainsFunc(
			taken,
			func(branch string) bool { return ref == branch || strings.HasPrefix(ref, branch+"/") },
		)
	}

	collides := func(candidate string) bool {
		return slices.ContainsFunc(
			taken,
			func(branch string) bool { return refsCollide(candidate, branch) },
		)
	}

	// A taken ref equal to the root, such as wt, blocks every branch under wt/ whatever the leaf.
	// Each taken ref blocks at most one root, so a free one is found within the size of taken.
	prefix := branchPrefix
	root := strings.TrimSuffix(branchPrefix, "/")

	for suffix := 2; suffix <= len(taken)+2 && blocked(prefix); suffix++ {
		prefix = root + "-" + strconv.Itoa(suffix) + "/"
	}

	candidate := prefix + first + rest
	for suffix := 2; suffix <= len(taken)+1 && collides(candidate); suffix++ {
		candidate = prefix + first + "-" + strconv.Itoa(suffix) + rest
	}

	return candidate
}

func Changes(ctx context.Context, directories []string) map[string]git.Diff {
	var (
		mutex   sync.Mutex
		group   sync.WaitGroup
		changes = make(map[string]git.Diff, len(directories))
	)

	for _, directory := range directories {
		group.Go(func() {
			output, err := git.Output(
				ctx,
				directory,
				"diff",
				"--no-ext-diff",
				"--no-textconv",
				"--shortstat",
				"HEAD",
				"--",
			)
			if err != nil {
				return
			}

			diff, ok := git.ParseShortStat(output)
			if !ok {
				return
			}

			mutex.Lock()
			defer mutex.Unlock()

			changes[directory] = diff
		})
	}

	group.Wait()

	return changes
}

func currentCheckout(locations []Location, dir string) int {
	if current := innermostCheckout(locations, dir); current >= 0 {
		return current
	}

	return slices.IndexFunc(locations, func(l Location) bool { return l.Where == WhereMain })
}

func innermostCheckout(locations []Location, dir string) int {
	current, depth := -1, -1

	for index, location := range locations {
		if location.Where != WhereMain && location.Where != WhereWorktree {
			continue
		}

		if within(dir, location.Directory) && len(resolved(location.Directory)) > depth {
			current, depth = index, len(resolved(location.Directory))
		}
	}

	return current
}

func slug(title string) string {
	var out strings.Builder

	dash := false

	for _, r := range strings.ToLower(title) {
		switch {
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			if dash && out.Len() > 0 {
				out.WriteByte('-')
			}

			out.WriteRune(r)

			dash = false
		default:
			dash = true
		}

		if out.Len() >= maxSlugRunes {
			break
		}
	}

	return out.String()
}

func refsCollide(a string, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func branchLocations(known branches, checkedOut []string, bases []string) []Location {
	locations := make([]Location, 0, len(known.local)*2+len(known.remote))

	for _, branch := range known.local {
		if !slices.Contains(checkedOut, branch) {
			locations = append(
				locations,
				Location{
					Where:     WhereBranch,
					Branch:    branch,
					Remote:    "",
					Directory: "",
					Task:      "",
					TaskTitle: "",
				},
			)
		}
	}

	for _, branch := range known.remote {
		locations = append(
			locations,
			Location{
				Where:     WhereBranch,
				Branch:    branch.name,
				Remote:    branch.remote,
				Directory: "",
				Task:      "",
				TaskTitle: "",
			},
		)
	}

	for _, branch := range known.local {
		if !slices.Contains(bases, branch) {
			locations = append(locations, newWorktreeFrom(branch))
		}
	}

	return locations
}

func checkouts(root string, worktrees []worktree, ledger Ledger) []Location {
	existing := make([]Location, 0, len(worktrees))

	for _, tree := range worktrees {
		if tree.prunable {
			continue
		}

		where := WhereWorktree
		if sameDirectory(tree.directory, root) {
			where = WhereMain
		}

		id, title := taskIn(ledger, tree.directory)
		existing = append(
			existing,
			Location{
				Where:     where,
				Branch:    tree.branch,
				Remote:    "",
				Directory: tree.directory,
				Task:      id,
				TaskTitle: title,
			},
		)
	}

	return existing
}

func taskIn(ledger Ledger, directory string) (string, string) {
	index := slices.IndexFunc(
		ledger.Tasks,
		func(record Record) bool { return sameDirectory(record.Directory, directory) },
	)
	if index < 0 {
		return "", ""
	}

	return ledger.Tasks[index].ID, ledger.Tasks[index].Title
}

func newWorktreeFrom(branch string) Location {
	return Location{
		Where:     WhereNew,
		Branch:    branch,
		Remote:    "",
		Directory: "",
		Task:      "",
		TaskTitle: "",
	}
}

func emptyLocation() Location {
	return Location{Where: "", Branch: "", Remote: "", Directory: "", Task: "", TaskTitle: ""}
}

func noBranches() branches {
	return branches{local: nil, remote: nil, refs: nil, starts: nil}
}

func emptyOffer() Offer {
	return Offer{
		Harnesses:  nil,
		Project:    "",
		Locations:  nil,
		Current:    -1,
		NextNumber: 0,
		Branches:   nil,
		Refs:       nil,
		Starts:     nil,
	}
}

func listBranches(ctx context.Context, root string, base string, describe bool) (branches, error) {
	format := []string{"%(refname)", "%(symref)"}

	if describe {
		aheadBehind, err := aheadBehindFormat(ctx, root, base)
		if err != nil {
			return noBranches(), err
		}

		format = append(format, "%(committerdate:unix)", aheadBehind, "%(contents:subject)")
	}

	found := branches{local: nil, remote: nil, refs: make(map[string]Ref), starts: nil}
	local := make(map[string]bool)

	var remotes []remoteBranch

	err := git.EachLine(ctx, root, func(line string) {
		record, _ := strings.CutSuffix(line, "\x00")

		fields := strings.SplitN(record, "\t", len(format))
		if len(fields) != len(format) {
			return
		}

		name, symref := fields[0], fields[1]
		if symref != "" {
			return
		}

		if branch, head := strings.CutPrefix(name, "refs/heads/"); head {
			local[branch] = true
			found.local = append(found.local, branch)
		} else if remote, branch, ok := strings.Cut(strings.TrimPrefix(name, "refs/remotes/"), "/"); ok {
			remotes = append(remotes, remoteBranch{remote: remote, name: branch})
		}

		if describe {
			found.refs[name] = refLine{
				committed:   fields[2],
				aheadBehind: fields[3],
				subject:     fields[4],
			}.ref()
		}
	}, "for-each-ref", "--sort=-committerdate", "--format="+strings.Join(format, "%09")+"%00",
		"refs/heads/", "refs/remotes/")
	if err != nil {
		return noBranches(), fmt.Errorf("list branches: %w", err)
	}

	for _, branch := range remotes {
		if !local[branch.name] {
			found.remote = append(found.remote, branch)
		}
	}

	return found, nil
}

func (r refLine) ref() Ref {
	committed, _ := strconv.ParseInt(r.committed, 10, 64)
	aheadText, behindText, _ := strings.Cut(r.aheadBehind, " ")
	ahead, _ := strconv.Atoi(aheadText)
	behind, _ := strconv.Atoi(behindText)

	return Ref{TimeUnix: committed, Subject: r.subject, Ahead: ahead, Behind: behind}
}

func aheadBehindFormat(ctx context.Context, root string, base string) (string, error) {
	for _, ref := range []string{"refs/heads/" + base, "refs/remotes/origin/" + base} {
		exists, err := refExists(ctx, root, ref)
		if err != nil {
			return "", err
		}

		if exists {
			return "%(ahead-behind:" + ref + ")", nil
		}
	}

	return "", nil
}

func listWorktrees(ctx context.Context, root string) ([]worktree, error) {
	output, err := git.Output(ctx, root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, fmt.Errorf("list worktrees: %w", err)
	}

	var worktrees []worktree

	for field := range strings.SplitSeq(output, "\x00") {
		if field == "" {
			continue
		}

		if directory, found := strings.CutPrefix(field, "worktree "); found {
			worktrees = append(
				worktrees,
				worktree{directory: directory, branch: "", prunable: false},
			)

			continue
		}

		if len(worktrees) == 0 {
			continue
		}

		current := &worktrees[len(worktrees)-1]

		if branch, found := strings.CutPrefix(field, "branch refs/heads/"); found {
			current.branch = branch
		}

		if field == "prunable" || strings.HasPrefix(field, "prunable ") {
			current.prunable = true
		}
	}

	for index := range worktrees {
		if _, err := os.Stat(worktrees[index].directory); err != nil {
			worktrees[index].prunable = true
		}
	}

	return worktrees, nil
}

func within(dir string, directory string) bool {
	if dir == "" || directory == "" {
		return false
	}

	relative, err := filepath.Rel(resolved(directory), resolved(dir))

	return err == nil && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func sameDirectory(a string, b string) bool {
	if a == "" || b == "" {
		return false
	}

	// git reports resolved paths, while project roots may be configured through a link.
	return resolved(a) == resolved(b)
}

func resolved(path string) string {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		return target
	}

	return filepath.Clean(path)
}

func startPoints(
	ctx context.Context,
	root string,
	locations []Location,
) (map[string]string, error) {
	starts := make(map[string]string)

	for _, location := range locations {
		if location.Where != WhereNew {
			continue
		}

		if _, seen := starts[location.Branch]; seen {
			continue
		}

		start, err := startPoint(ctx, root, location.Branch)
		if err != nil {
			return nil, err
		}

		starts[location.Branch] = start
	}

	return starts, nil
}
