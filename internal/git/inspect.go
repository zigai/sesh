package git

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxGitMetaBytes       = 4096
	maxGitConfigBytes     = 1 << 20
	maxGitPackedBytes     = 8 << 20
	maxSymrefDepth        = 4
	sha1HexLength         = 40
	sha256HexLength       = 64
	reftableInvalidRef    = ".invalid"
	minSectionHeaderBytes = 3
)

type Location struct {
	Worktree  string
	GitDir    string
	CommonDir string
}

// Locate discovers a repository's worktree, git dir, and common dir directly from .git metadata.
// It returns ok=false when the layout is unusual so callers can fall back to git rev-parse.
func Locate(dir string) (Location, bool) {
	if !filepath.IsAbs(dir) {
		return Location{}, false
	}

	info, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Location{}, true
		}

		return Location{}, false
	}

	if !info.IsDir() {
		return Location{}, true
	}

	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Location{}, false
	}

	// Only use the fast path when no symlink differs from the cleaned input path, matching
	// git rev-parse --path-format=absolute without duplicating symlink semantics.
	if resolved != filepath.Clean(dir) {
		return Location{}, false
	}

	cur := resolved
	for {
		dotGit := filepath.Join(cur, ".git")

		fi, statErr := os.Lstat(dotGit)
		if statErr == nil {
			return resolveDotGit(cur, dotGit, fi)
		}

		if !errors.Is(statErr, os.ErrNotExist) {
			return Location{}, false
		}

		if looksLikeBareRepo(cur) {
			return Location{}, false
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return Location{}, true
		}

		cur = parent
	}
}

// HeadBranch reads the checked-out branch name from <gitDir>/HEAD.
// It returns ok=false when the ref backend is non-files (e.g. reftable) or unreadable.
func HeadBranch(gitDir string) (string, bool, bool) {
	data, err := readSmallFile(filepath.Join(gitDir, "HEAD"), maxGitMetaBytes)
	if err != nil {
		return "", false, false
	}

	line := strings.TrimSpace(string(data))
	if rest, isRef := strings.CutPrefix(line, "ref:"); isRef {
		target := strings.TrimSpace(rest)
		if branch, isHead := strings.CutPrefix(target, "refs/heads/"); isHead {
			if branch == "" || branch == reftableInvalidRef {
				return "", false, false
			}

			return branch, false, true
		}

		return "", false, false
	}

	if validHexOID(line) {
		return "", true, true
	}

	return "", false, false
}

// HasRemote reports whether <commonDir>/config defines at least one remote.
// It returns ok=false if config includes are present and no local remote block was seen.
func HasRemote(commonDir string) (bool, bool) {
	data, err := readSmallFile(filepath.Join(commonDir, "config"), maxGitConfigBytes)
	if err != nil {
		return false, false
	}

	hasInclude := false

	for rawLine := range bytes.SplitSeq(data, []byte{'\n'}) {
		section, ok := configSectionName(string(rawLine))
		if !ok {
			continue
		}

		if strings.EqualFold(section, "remote") {
			return true, true
		}

		if strings.EqualFold(section, "include") || strings.EqualFold(section, "includeif") {
			hasInclude = true
		}
	}

	if hasInclude {
		return false, false
	}

	return false, true
}

// DefaultOriginBranch reads refs/remotes/origin/HEAD for a files-backend repository.
// It returns ("", true) when origin/HEAD is definitively absent and ok=false when fallback is needed.
func DefaultOriginBranch(gitDir string, commonDir string) (string, bool) {
	if _, _, ok := HeadBranch(gitDir); !ok {
		return "", false
	}

	data, err := readSmallFile(
		filepath.Join(commonDir, "refs", "remotes", "origin", "HEAD"),
		maxGitMetaBytes,
	)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", true
		}

		return "", false
	}

	line := strings.TrimSpace(string(data))
	if rest, isRef := strings.CutPrefix(line, "ref:"); isRef {
		target := strings.TrimSpace(rest)
		if branch, ok := strings.CutPrefix(target, "refs/remotes/origin/"); ok && branch != "" {
			return branch, true
		}
	}

	return "", false
}

// ResolveRefOID resolves a git ref (including symrefs like refs/remotes/origin/HEAD) to its hex OID.
func ResolveRefOID(gitDir string, commonDir string, ref string) (string, bool) {
	if _, _, ok := HeadBranch(gitDir); !ok {
		return "", false
	}

	current := ref
	for range maxSymrefDepth {
		if !strings.HasPrefix(current, "refs/") || strings.Contains(current, "..") {
			return "", false
		}

		refPath := filepath.Join(commonDir, filepath.FromSlash(current))

		data, err := readSmallFile(refPath, maxGitMetaBytes)
		if err == nil {
			line := strings.TrimSpace(string(data))
			if rest, isRef := strings.CutPrefix(line, "ref:"); isRef {
				current = strings.TrimSpace(rest)

				continue
			}

			if validHexOID(line) {
				return line, true
			}

			return "", false
		}

		if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}

		return lookupPackedRef(commonDir, current)
	}

	return "", false
}

func configSectionName(rawLine string) (string, bool) {
	line := strings.TrimSpace(rawLine)
	if len(line) < minSectionHeaderBytes || line[0] != '[' ||
		!strings.ContainsRune(line[1:], ']') {
		return "", false
	}

	end := strings.IndexAny(line[1:], " \t.\"]")
	if end <= 0 {
		return "", false
	}

	return line[1 : 1+end], true
}

func resolveDotGit(worktree string, dotGit string, fi os.FileInfo) (Location, bool) {
	if fi.IsDir() {
		return resolveDotGitDir(worktree, dotGit)
	}

	if !fi.Mode().IsRegular() {
		return Location{}, false
	}

	return resolveDotGitFile(worktree, dotGit)
}

func resolveDotGitDir(worktree string, dotGit string) (Location, bool) {
	if _, err := os.Stat(filepath.Join(dotGit, "HEAD")); err != nil {
		return Location{}, false
	}

	commonDir, ok := resolveCommonDir(dotGit)
	if !ok {
		return Location{}, false
	}

	return Location{Worktree: worktree, GitDir: dotGit, CommonDir: commonDir}, true
}

func resolveDotGitFile(worktree string, dotGit string) (Location, bool) {
	data, err := readSmallFile(dotGit, maxGitMetaBytes)
	if err != nil {
		return Location{}, false
	}

	line := strings.TrimSpace(string(data))

	rawDir, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return Location{}, false
	}

	gitDir := strings.TrimSpace(rawDir)
	if gitDir == "" {
		return Location{}, false
	}

	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktree, gitDir)
	}

	gitDir = filepath.Clean(gitDir)

	resolvedGitDir, err := filepath.EvalSymlinks(gitDir)
	if err != nil || resolvedGitDir != gitDir {
		return Location{}, false
	}

	return resolveDotGitDir(worktree, gitDir)
}

func resolveCommonDir(gitDir string) (string, bool) {
	data, err := readSmallFile(filepath.Join(gitDir, "commondir"), maxGitMetaBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return gitDir, true
		}

		return "", false
	}

	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return "", false
	}

	commonDir := raw
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDir, commonDir)
	}

	commonDir = filepath.Clean(commonDir)

	resolved, err := filepath.EvalSymlinks(commonDir)
	if err != nil || resolved != commonDir {
		return "", false
	}

	return commonDir, true
}

func looksLikeBareRepo(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		return false
	}

	objInfo, objErr := os.Stat(filepath.Join(dir, "objects"))
	refsInfo, refsErr := os.Stat(filepath.Join(dir, "refs"))

	return objErr == nil && objInfo.IsDir() && refsErr == nil && refsInfo.IsDir()
}

func lookupPackedRef(commonDir string, ref string) (string, bool) {
	data, err := readSmallFile(filepath.Join(commonDir, "packed-refs"), maxGitPackedBytes)
	if err != nil {
		return "", false
	}

	suffix := []byte(" " + ref)

	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(line) == 0 || line[0] == '#' || line[0] == '^' {
			continue
		}

		if bytes.HasSuffix(line, suffix) {
			oid := string(line[:len(line)-len(suffix)])
			if validHexOID(oid) {
				return oid, true
			}
		}
	}

	return "", false
}

func readSmallFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat git metadata: %w", err)
	}

	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, ErrOutputTooLarge
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read git metadata: %w", err)
	}

	return data, nil
}

func validHexOID(s string) bool {
	if len(s) != sha1HexLength && len(s) != sha256HexLength {
		return false
	}

	for i := range len(s) {
		c := s[i]

		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !isHex {
			return false
		}
	}

	return true
}
