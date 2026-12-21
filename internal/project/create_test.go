package project_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zigai/sesh/internal/project"
)

func TestCreateMakesAnEmptyRepositoryInTheFirstRoot(t *testing.T) {
	root := mkdir(t, filepath.Join(realTempDir(t), "code"))
	catalog := newCatalog(t, []string{root}, nil)

	created, err := catalog.Create(t.Context(), "notes")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	want := project.Project{
		Root: filepath.Join(root, "notes"),
		Name: "notes",
		Kind: project.KindGit,
	}
	if created != want {
		t.Fatalf("Create() = %+v, want %+v", created, want)
	}

	if info, err := os.Stat(filepath.Join(root, "notes", ".git")); err != nil || !info.IsDir() {
		t.Fatalf("created project has no repository: %v", err)
	}
}

func TestCreateRefusesNamesOutsideTheRootAndExistingDirectories(t *testing.T) {
	root := mkdir(t, filepath.Join(realTempDir(t), "code"))
	mkdir(t, filepath.Join(root, "taken"))
	catalog := newCatalog(t, []string{root}, nil)

	for _, name := range []string{"", ".hidden", "..", "a/b", "line\nbreak"} {
		if _, err := catalog.Create(t.Context(), name); !errors.Is(err, project.ErrNameInvalid) {
			t.Errorf("Create(%q) error = %v, want ErrNameInvalid", name, err)
		}
	}

	if _, err := catalog.Create(t.Context(), "taken"); !errors.Is(err, project.ErrExists) {
		t.Errorf("Create(taken) error = %v, want ErrExists", err)
	}

	if _, err := newCatalog(
		t,
		nil,
		nil,
	).Create(t.Context(), "notes"); !errors.Is(
		err,
		project.ErrNoRoot,
	) {
		t.Errorf("Create() without roots error = %v, want ErrNoRoot", err)
	}
}

func TestCreateRemovesTheDirectoryWhenGitInitFails(t *testing.T) {
	root := mkdir(t, filepath.Join(realTempDir(t), "code"))
	catalog := newCatalog(t, []string{root}, nil)

	path := os.Getenv("PATH")
	bin := mkdir(t, filepath.Join(realTempDir(t), "bin"))

	failing := filepath.Join(bin, "git")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", bin)

	_, err := catalog.Create(t.Context(), "notes")
	if err == nil || errors.Is(err, project.ErrExists) {
		t.Fatalf("Create() error = %v, want a git init failure", err)
	}

	if _, err := os.Lstat(filepath.Join(root, "notes")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed Create() left the project directory behind: %v", err)
	}

	t.Setenv("PATH", path)

	if _, err := catalog.Create(t.Context(), "notes"); err != nil {
		t.Fatalf("Create() retry after the cause was fixed = %v", err)
	}
}

func TestCloneResolvesARelativeSourceFromTheWorkingDirectory(t *testing.T) {
	base := realTempDir(t)
	cwd := mkdir(t, filepath.Join(base, "workspace"))
	initRepository(t, filepath.Join(cwd, "upstream", "widget"))
	t.Chdir(cwd)

	root := mkdir(t, filepath.Join(base, "code"))
	catalog := newCatalog(t, []string{root}, nil)

	cloned, err := catalog.Clone(t.Context(), "upstream/widget")
	if err != nil {
		t.Fatalf("Clone() error = %v", err)
	}

	if want := filepath.Join(root, "widget"); cloned.Root != want || cloned.Name != "widget" {
		t.Fatalf("Clone() = %+v, want widget at %s", cloned, want)
	}
}

func TestCloneNamesTheProjectAfterTheRepository(t *testing.T) {
	base := realTempDir(t)
	source := initRepository(t, filepath.Join(base, "upstream", "widget"))
	bare := filepath.Join(base, "remote", "widget.git")
	runGit(t, base, "clone", "-q", "--bare", source, bare)

	root := mkdir(t, filepath.Join(base, "code"))
	catalog := newCatalog(t, []string{root}, nil)

	cloned, err := catalog.Clone(t.Context(), "file://"+bare+"/")
	if err != nil {
		t.Fatalf("Clone() error = %v", err)
	}

	if cloned.Name != "widget" || cloned.Root != filepath.Join(root, "widget") {
		t.Fatalf("Clone() = %+v, want widget under the root", cloned)
	}

	if _, err := catalog.Clone(t.Context(), "file://"+bare); !errors.Is(err, project.ErrExists) {
		t.Fatalf("second Clone() error = %v, want ErrExists", err)
	}
}

func TestCreateInitializesMissingFirstRootAndReportsUncreatableRoot(t *testing.T) {
	base := realTempDir(t)
	missingRoot := filepath.Join(base, "Projects")
	catalog := newCatalog(t, []string{missingRoot}, nil)

	created, err := catalog.Create(t.Context(), "demo")
	if err != nil {
		t.Fatalf("Create() with missing first root error = %v", err)
	}

	if created.Name != "demo" || created.Root != filepath.Join(missingRoot, "demo") {
		t.Fatalf("Create() = %+v, want demo under %s", created, missingRoot)
	}

	blocker := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	blockedCatalog := newCatalog(t, []string{filepath.Join(blocker, "child")}, nil)
	if _, err := blockedCatalog.Create(
		t.Context(),
		"demo",
	); !errors.Is(
		err,
		project.ErrRootMissing,
	) {
		t.Fatalf("Create() under non-directory root error = %v, want ErrRootMissing", err)
	}

	if _, err := catalog.Create(
		t.Context(),
		strings.Repeat("a", 300),
	); errors.Is(
		err,
		project.ErrExists,
	) ||
		!errors.Is(err, project.ErrNameInvalid) {
		t.Fatalf("Create(300 bytes) error = %v, want ErrNameInvalid and not ErrExists", err)
	}
}
