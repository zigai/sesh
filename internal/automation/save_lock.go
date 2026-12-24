//go:build linux || darwin

package automation

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/samber/oops"
)

const SaveLockName = "autosave.lock"

const (
	SaveLockNonBlocking SaveLockMode = iota
	SaveLockBlocking
)

var (
	ErrSaveLockBusy      = errors.New("autosave lock is held by another process")
	ErrSaveLockPathEmpty = errors.New("autosave lock path is empty")
	ErrRuntimeDirInvalid = errors.New("runtime directory must be clean and absolute")
)

type SaveLockMode int

type SaveLock struct {
	release func() error
}

// Release never removes the lock file: unlinking an flock-guarded path races with other holders.
func (l *SaveLock) Release() error {
	if l == nil || l.release == nil {
		return nil
	}

	return l.release()
}

func SaveLockPath() string {
	dir, err := ResolveRuntimeDir(os.Getenv("XDG_RUNTIME_DIR"))
	if err != nil {
		return ""
	}

	return filepath.Join(dir, SaveLockName)
}

func ResolveRuntimeDir(runtimeDir string) (string, error) {
	runtimeDir = strings.TrimSpace(runtimeDir)
	if runtimeDir == "" {
		runtimeDir = filepath.Clean(filepath.Join(os.TempDir(), "sesh-"+currentUserIDForPath()))
	}

	if !filepath.IsAbs(runtimeDir) || filepath.Clean(runtimeDir) != runtimeDir {
		return "", oops.In("automation").
			Code("runtime_dir_invalid").
			With("operation", "resolve_runtime_dir", "dir", runtimeDir).
			Wrapf(ErrRuntimeDirInvalid, "runtime directory %q must be clean and absolute", runtimeDir)
	}

	return filepath.Join(runtimeDir, "sesh"), nil
}

func AcquireSaveLock(ctx context.Context, path string, mode SaveLockMode) (*SaveLock, bool, error) {
	if path == "" {
		return nil, false, oops.In("automation").
			Code("save_lock_failed").
			With("operation", "acquire_save_lock").
			Wrap(ErrSaveLockPathEmpty)
	}

	dir, err := openSaveLockDir(filepath.Dir(path))
	if err != nil {
		return nil, false, err
	}

	lock, acquired, err := acquireSaveLockFile(ctx, dir, filepath.Base(path), mode)
	if err != nil || !acquired {
		return lock, acquired, errors.Join(err, dir.Close())
	}

	return lock, true, nil
}

func AcquireSaveLockNonBlocking(ctx context.Context, path string) (*SaveLock, error) {
	lock, acquired, err := AcquireSaveLock(ctx, path, SaveLockNonBlocking)
	if err != nil {
		return nil, err
	}

	if !acquired {
		return nil, oops.In("automation").
			Code("save_lock_busy").
			With("operation", "try_acquire_save_lock").
			Wrap(ErrSaveLockBusy)
	}

	return lock, nil
}

func currentUserIDForPath() string {
	if current, err := user.Current(); err == nil && current != nil {
		if id := userIdentityPathComponent(current.Uid); id != "" {
			return id
		}
	}

	for _, key := range []string{"UID", "USER", "USERNAME", "HOME"} {
		if id := userIdentityPathComponent(os.Getenv(key)); id != "" {
			return id
		}
	}

	if home, err := os.UserHomeDir(); err == nil {
		if id := userIdentityPathComponent(home); id != "" {
			return id
		}
	}

	return "process-" + strconv.Itoa(os.Getpid())
}

func userIdentityPathComponent(identity string) string {
	identity = strings.TrimSpace(identity)
	if identity == "" {
		return ""
	}

	if _, err := strconv.ParseUint(identity, 10, 64); err == nil {
		return identity
	}

	digest := sha256.Sum256([]byte(identity))

	return fmt.Sprintf("user-%x", digest[:8])
}

func onceRelease(release func() error) func() error {
	return sync.OnceValue(release)
}
