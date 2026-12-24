package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/samber/oops"

	"github.com/zigai/sesh/internal/git"
)

const (
	projectDirMode      = 0o755
	maxProjectNameBytes = 255
)

var (
	ErrNoRoot      = errors.New("no project root is configured")
	ErrRootMissing = errors.New("project root directory does not exist")
	ErrNameInvalid = errors.New("project name must be a plain directory name")
	ErrExists      = errors.New("project directory already exists")
)

func (c Catalog) Clone(ctx context.Context, url string) (Project, error) {
	dir, err := c.createDirectory(repositoryName(url))
	if err != nil {
		return Project{}, err
	}

	source, err := resolveCloneURL(url)
	if err != nil {
		return Project{}, err
	}

	if _, err := git.Output(
		ctx,
		filepath.Dir(dir),
		"clone",
		"--quiet",
		"--",
		source,
		dir,
	); err != nil {
		return Project{}, oops.In("project").
			Code("project_clone_failed").
			With("operation", "clone_project").
			Wrap(err)
	}

	return gitProject(dir), nil
}

func (c Catalog) Create(ctx context.Context, name string) (Project, error) {
	dir, err := c.createDirectory(name)
	if err != nil {
		return Project{}, err
	}

	if err := os.Mkdir(dir, projectDirMode); err != nil {
		return Project{}, oops.In("project").
			Code("project_create_failed").
			With("operation", "create_project").
			Wrap(err)
	}

	if _, err := git.Output(ctx, dir, "init", "--quiet"); err != nil {
		return Project{}, errors.Join(
			oops.In("project").
				Code("project_create_failed").
				With("operation", "init_project").
				Wrap(err),
			removeCreatedDirectory(dir),
		)
	}

	return gitProject(dir), nil
}

func (c Catalog) createDirectory(name string) (string, error) {
	if len(c.roots) == 0 {
		return "", ErrNoRoot
	}

	if name == "" || len(name) > maxProjectNameBytes || strings.HasPrefix(name, ".") ||
		strings.ContainsAny(name, "/\x00") || containsControl(name) {
		return "", fmt.Errorf("%w: %q", ErrNameInvalid, name)
	}

	if _, err := os.Stat(c.roots[0]); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(c.roots[0], projectDirMode); mkErr != nil {
			return "", oops.In("project").
				Code("project_create_failed").
				With("operation", "create_root", "root", c.roots[0]).
				Wrap(fmt.Errorf("%w: %s (%s)", ErrRootMissing, c.roots[0], mkErr.Error()))
		}
	}

	root, err := filepath.EvalSymlinks(c.roots[0])
	if err != nil {
		return "", oops.In("project").
			Code("project_create_failed").
			With("operation", "resolve_root", "root", c.roots[0]).
			Wrap(fmt.Errorf("%w: %s (%s)", ErrRootMissing, c.roots[0], err.Error()))
	}

	dir := filepath.Join(root, name)
	if _, err := os.Lstat(dir); err == nil {
		return "", fmt.Errorf("%w: %s", ErrExists, name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", oops.In("project").
			Code("project_create_failed").
			With("operation", "inspect_project_directory").
			Wrap(err)
	}

	return dir, nil
}

func removeCreatedDirectory(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return oops.In("project").
			Code("project_create_failed").
			With("operation", "remove_failed_project").
			Wrap(err)
	}

	return nil
}

func resolveCloneURL(url string) (string, error) {
	if filepath.IsAbs(url) || strings.HasPrefix(url, "~") || cloneURLIsRemote(url) {
		return url, nil
	}

	absolute, err := filepath.Abs(url)
	if err != nil {
		return "", oops.In("project").
			Code("project_clone_failed").
			With("operation", "resolve_clone_url").
			Wrap(err)
	}

	return absolute, nil
}

// cloneURLIsRemote follows git's rule that a colon before the first slash marks a scp-like
// remote, so only the remaining relative values are local paths.
func cloneURLIsRemote(url string) bool {
	colon := strings.Index(url, ":")
	if colon < 0 {
		return false
	}

	slash := strings.Index(url, "/")

	return slash < 0 || colon < slash
}

func repositoryName(url string) string {
	// Matches the directory name git clone itself would choose.
	trimmed := strings.TrimRight(url, "/")
	if index := strings.LastIndexAny(trimmed, "/:"); index >= 0 {
		trimmed = trimmed[index+1:]
	}

	return strings.TrimSuffix(trimmed, ".git")
}

func containsControl(value string) bool {
	return strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r == 0x7f })
}
