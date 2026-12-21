package task

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zigai/sesh/internal/git"
)

const (
	manyRemoteBranches = 10_000
	longSubject        = "Describe a change in enough words that every listed ref carries a long subject line"
)

func TestListBranchesKeepsEveryBranchWhenARepositoryHasTenThousandRemoteBranches(t *testing.T) {
	root := repositoryWithManyRemoteBranches(t)

	for _, describe := range []bool{false, true} {
		t.Run(fmt.Sprintf("describe=%t", describe), func(t *testing.T) {
			known, err := listBranches(t.Context(), root, "main", describe)
			if err != nil {
				t.Fatalf("listBranches() error = %v", err)
			}

			local := slices.Sorted(slices.Values(known.local))
			if want := []string{"feature-00001", "local-only", "main"}; !slices.Equal(local, want) {
				t.Fatalf("local = %v, want %v", local, want)
			}

			if len(known.remote) != manyRemoteBranches-1 {
				t.Fatalf("got %d remote branches, want %d", len(known.remote), manyRemoteBranches-1)
			}

			remote := make(map[string]bool, len(known.remote))
			for _, branch := range known.remote {
				if branch.remote != "origin" {
					t.Fatalf(
						"remote branch %q has remote %q, want origin",
						branch.name,
						branch.remote,
					)
				}

				remote[branch.name] = true
			}

			for _, name := range []string{"feature-00000", "feature-09999"} {
				if !remote[name] {
					t.Fatalf("remote branches lack %q", name)
				}
			}

			for _, name := range []string{"feature-00001", "main", "HEAD"} {
				if remote[name] {
					t.Fatalf("remote branches list %q", name)
				}
			}

			if !describe {
				return
			}

			if want := 3 + manyRemoteBranches + 1; len(known.refs) != want {
				t.Fatalf("got %d described refs, want %d", len(known.refs), want)
			}

			last := known.refs["refs/remotes/origin/feature-09999"]
			if last.Subject != longSubject || last.TimeUnix == 0 {
				t.Fatalf(
					"refs/remotes/origin/feature-09999 = %+v, want subject %q and a commit time",
					last,
					longSubject,
				)
			}
		})
	}
}

func TestNewBranchKeepsThePreferredNameWhenItIsFree(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name  string
		title string
		base  string
		taken []string
		want  string
	}{
		{name: "slug", title: "fix login", base: "main", taken: nil, want: "wt/fix-login"},
		{
			name:  "numbered",
			title: "",
			base:  "main",
			taken: []string{"wt/main"},
			want:  "wt/main-2/1",
		},
		{
			name:  "leaf",
			title: "fix login",
			base:  "main",
			taken: []string{"wt/fix-login"},
			want:  "wt/fix-login-2",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := NewBranch(test.title, test.base, 1, test.taken)
			if got != test.want {
				t.Fatalf("NewBranch() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestNewBranchDoesNotCollideWithTakenRefs(t *testing.T) {
	t.Parallel()

	pool := []string{"wt", "wt/fix", "main", "wt/fix-login", "wt/bug"}

	for _, title := range []string{"fix login", "bug", "", "a/b"} {
		for _, base := range []string{"main", "develop"} {
			for _, first := range pool {
				for _, second := range pool {
					if first == second {
						continue
					}

					taken := []string{first, second}
					branch := NewBranch(title, base, 1, taken)

					t.Run(title+"_"+base+"_"+first+"_"+second, func(t *testing.T) {
						t.Parallel()

						for _, ref := range taken {
							if refCollides(branch, ref) {
								t.Fatalf(
									"NewBranch(%q, %q, 1, %v) = %q, collides with %q",
									title,
									base,
									taken,
									branch,
									ref,
								)
							}
						}
					})
				}
			}
		}
	}
}

func repositoryWithManyRemoteBranches(t *testing.T) string {
	t.Helper()

	root := t.TempDir()

	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{
			"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false",
			"commit", "-q", "--no-verify", "--allow-empty", "-m", longSubject,
		},
		{"branch", "local-only"},
		{"branch", "feature-00001"},
	} {
		if _, err := git.Output(t.Context(), root, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}

	head, err := git.Output(t.Context(), root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}

	var updates strings.Builder

	fmt.Fprintf(&updates, "create refs/remotes/origin/main %s\n", head)

	for number := range manyRemoteBranches {
		fmt.Fprintf(&updates, "create refs/remotes/origin/feature-%05d %s\n", number, head)
	}

	command := exec.CommandContext(t.Context(), "git", "update-ref", "--stdin")
	command.Dir = root
	command.Stdin = strings.NewReader(updates.String())

	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref --stdin: %v: %s", err, output)
	}

	if _, err := git.Output(
		t.Context(),
		root,
		"symbolic-ref",
		"refs/remotes/origin/HEAD",
		"refs/remotes/origin/main",
	); err != nil {
		t.Fatalf("git symbolic-ref: %v", err)
	}

	return root
}

func refCollides(a string, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func TestListWorktreesHandlesNewlineInPath(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	root := filepath.Join(base, "repo")
	wt := base + string(filepath.Separator) + "wt\nnewline"

	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) {
		t.Helper()

		if _, err := git.Output(t.Context(), root, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}

	run("init", "-q", "-b", "main", ".")
	run("config", "user.email", "a@b.c")
	run("config", "user.name", "t")

	if err := os.WriteFile(filepath.Join(root, "f"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	run("add", "f")
	run("commit", "-qm", "init")
	run("worktree", "add", "-q", wt, "-b", "feat")

	trees, err := listWorktrees(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}

	found := false

	for _, tree := range trees {
		if tree.branch == "feat" {
			found = true

			if tree.directory != wt || tree.prunable {
				t.Fatalf("feat worktree = %q prunable=%v, want %q prunable=false",
					tree.directory, tree.prunable, wt)
			}
		}
	}

	if !found {
		t.Fatalf("missing feat worktree in %+v", trees)
	}
}
