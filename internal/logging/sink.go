//go:build linux || darwin

package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"

	"github.com/zigai/sesh/internal/privatefs"
)

const (
	parentDirectoryMode fs.FileMode = 0o700
	logFileMode         fs.FileMode = 0o600

	failureNoticeInterval = time.Minute
)

type sinkFile interface {
	io.Writer
	io.Closer
}

// Sink writes records to the log file. Its loggers check the sink's level on every record, so
// SetLevel also reaches loggers derived before the change.
type Sink struct {
	//exhaustruct:optional
	mu sync.Mutex
	//exhaustruct:optional
	level levelGate

	path      string
	baseName  string
	parentDir *os.File
	file      sinkFile
	lockFile  *os.File
	rotation  *rotationState
	logger    zerolog.Logger
	failures  writeFailures
	closeErr  error
	closed    bool
}

// writeFailures keeps the first and last write failure since the last Close and a count, so a sink
// that keeps failing holds bounded memory. Failure and recovery notices go to fallback at most once
// per failureNoticeInterval.
type writeFailures struct {
	first          error
	last           error
	count          uint64
	dropped        uint64
	failing        bool
	lastNoticeTime time.Time
	fallback       io.Writer
}

// levelGate holds a zerolog level that loggers check through their sampler before building an
// event, and that the writer checks again before writing it.
type levelGate struct {
	value atomic.Int32
}

type timestampHook struct{}

func (timestampHook) Run(event *zerolog.Event, _ zerolog.Level, _ string) {
	event.Str("time", time.Now().UTC().Format(time.RFC3339Nano))
}

func Open(path string) (*Sink, error) {
	return OpenWithPolicy(path, DefaultRotationPolicy())
}

// OpenWithPolicy opens the log file at path. A policy with MaxBytes <= 0 never rotates; one with
// BackupCount <= 0 replaces the file with a new empty one instead of keeping backups.
func OpenWithPolicy(path string, policy RotationPolicy) (*Sink, error) {
	cleanPath, err := validateInitialPath(path)
	if err != nil {
		return nil, err
	}

	parentFile, baseName, err := openPinnedParentDir(cleanPath, true)
	if err != nil {
		return nil, err
	}

	lockFile, err := acquireProcessLockFile(parentFile, baseName)
	if err != nil {
		closeErr := parentFile.Close()

		return nil, errors.Join(err, closeErr)
	}

	sink, err := setupSinkFiles(parentFile, lockFile, cleanPath, baseName, policy)
	if err != nil {
		unlockErr := setLogFileLock(lockFile, unix.LOCK_UN)
		closeLockErr := lockFile.Close()
		closeParentErr := parentFile.Close()

		return nil, errors.Join(err, unlockErr, closeLockErr, closeParentErr)
	}

	unlockErr := setLogFileLock(lockFile, unix.LOCK_UN)
	if unlockErr != nil {
		closeErr := sink.Close()

		return nil, errors.Join(unlockErr, closeErr)
	}

	return sink, nil
}

func setupSinkFiles(
	parentFile *os.File,
	lockFile *os.File,
	cleanPath string,
	baseName string,
	policy RotationPolicy,
) (*Sink, error) {
	if err := cleanStaleRotationTemp(parentFile, baseName); err != nil {
		return nil, err
	}

	file, err := openOrCreateActiveFile(parentFile, cleanPath, baseName)
	if err != nil {
		return nil, err
	}

	if err := recoverLogTail(file); err != nil {
		closeErr := file.Close()

		return nil, errors.Join(err, closeErr)
	}

	sink := newRotatingSink(file, cleanPath, baseName, parentFile, policy)
	sink.lockFile = lockFile

	return sink, nil
}

func validateInitialPath(path string) (string, error) {
	if path == "" {
		return "", wrapErr(ErrLogPathEmpty, "log_path_empty", "validate log path")
	}

	cleanPath := filepath.Clean(path)

	pathInfo, lstatErr := os.Lstat(cleanPath)
	if lstatErr == nil && (pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.Mode().IsRegular()) {
		return "", wrapErr(ErrLogPathNotRegular, "log_path_not_regular", "inspect log file")
	}

	return cleanPath, nil
}

func openPinnedParentDir(path string, create bool) (*os.File, string, error) {
	if path == "" {
		return nil, "", wrapErr(ErrLogPathEmpty, "log_path_empty", "validate log path")
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, "", wrapErr(err, "log_open_failed", "resolve absolute log path")
	}

	cleanPath := filepath.Clean(absPath)
	baseName := filepath.Base(cleanPath)

	parentPath, err := privatefs.ResolveSystemSymlinks(filepath.Dir(cleanPath))
	if err != nil {
		return nil, "", wrapErr(err, "log_open_failed", "resolve system symbolic links")
	}

	rootFd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", wrapErr(err, "log_open_failed", "open filesystem root")
	}

	currentFd := rootFd

	for part := range strings.SplitSeq(strings.TrimPrefix(parentPath, "/"), "/") {
		if part == "" || part == "." {
			continue
		}

		nextFd, compErr := openNextParentComponent(currentFd, part, create)
		if compErr != nil {
			return nil, "", compErr
		}

		currentFd = nextFd
	}

	return os.NewFile(uintptr(currentFd), parentPath), baseName, nil
}

func openNextParentComponent(currentFd int, part string, create bool) (int, error) {
	nextFd, openErr := unix.Openat(
		currentFd,
		part,
		unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		0,
	)
	if openErr != nil {
		if create && errors.Is(openErr, unix.ENOENT) {
			mkErr := unix.Mkdirat(currentFd, part, uint32(parentDirectoryMode))
			if mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				closeErr := unix.Close(currentFd)

				return -1, errors.Join(
					wrapErr(mkErr, "log_open_failed", "create directory component"),
					closeErr,
				)
			}

			nextFd, openErr = unix.Openat(
				currentFd,
				part,
				unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
				0,
			)
		}

		if openErr != nil {
			return -1, handleOpenatError(currentFd, part, openErr)
		}
	}

	closeErr := unix.Close(currentFd)
	if closeErr != nil {
		return -1, wrapErr(
			errors.Join(closeErr, unix.Close(nextFd)),
			"log_open_failed",
			"close parent directory component",
		)
	}

	return nextFd, nil
}

func handleOpenatError(currentFd int, part string, openErr error) error {
	var (
		stat   unix.Stat_t
		retErr error
	)

	if fstatErr := unix.Fstatat(currentFd, part, &stat, unix.AT_SYMLINK_NOFOLLOW); fstatErr == nil {
		if stat.Mode&unix.S_IFMT == unix.S_IFLNK || stat.Mode&unix.S_IFMT != unix.S_IFDIR {
			retErr = wrapErr(
				ErrLogPathNotRegular,
				"log_path_not_regular",
				"parent directory component is not regular",
			)
		}
	}

	closeErr := unix.Close(currentFd)
	if retErr != nil {
		return errors.Join(retErr, closeErr)
	}

	if errors.Is(openErr, unix.ELOOP) || errors.Is(openErr, unix.ENOTDIR) {
		return errors.Join(
			wrapErr(
				ErrLogPathNotRegular,
				"log_path_not_regular",
				"parent directory component is not regular",
			),
			closeErr,
		)
	}

	return errors.Join(wrapErr(openErr, "log_open_failed", "open directory component"), closeErr)
}

func acquireProcessLockFile(parentFile *os.File, baseName string) (*os.File, error) {
	lockFile, err := openProcessLockFileDescriptor(parentFile, baseName)
	if err != nil {
		return nil, err
	}

	if err := setLogFileLock(lockFile, unix.LOCK_EX); err != nil {
		closeErr := lockFile.Close()

		return nil, errors.Join(err, closeErr)
	}

	return lockFile, nil
}

func acquireProcessLockFileWithContext(
	ctx context.Context,
	parentFile *os.File,
	baseName string,
) (*os.File, error) {
	lockFile, err := openProcessLockFileDescriptor(parentFile, baseName)
	if err != nil {
		return nil, err
	}

	if err := setLogFileLockContext(ctx, lockFile, unix.LOCK_EX); err != nil {
		closeErr := lockFile.Close()

		return nil, errors.Join(err, closeErr)
	}

	return lockFile, nil
}

func openProcessLockFileDescriptor(parentFile *os.File, baseName string) (*os.File, error) {
	parentFd := int(parentFile.Fd())
	lockName := baseName + ".lock"

	lockFd, err := privatefs.OpenFileAt(
		parentFd,
		lockName,
		unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK,
	)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, wrapErr(ErrLogPathNotRegular, "log_path_not_regular", "open log lock file")
		}

		return nil, wrapErr(err, "log_lock_failed", "open log lock file")
	}

	var stat unix.Stat_t
	if err := unix.Fstat(lockFd, &stat); err != nil {
		closeErr := unix.Close(lockFd)

		return nil, errors.Join(wrapErr(err, "log_lock_failed", "inspect log lock file"), closeErr)
	}

	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		closeErr := unix.Close(lockFd)

		return nil, errors.Join(
			wrapErr(ErrLogPathNotRegular, "log_path_not_regular", "inspect log lock file"),
			closeErr,
		)
	}

	if fs.FileMode(stat.Mode).Perm() != logFileMode {
		if err := unix.Fchmod(lockFd, 0o600); err != nil {
			closeErr := unix.Close(lockFd)

			return nil, errors.Join(
				wrapErr(err, "log_lock_failed", "set log lock file permissions"),
				closeErr,
			)
		}
	}

	if _, err := unix.FcntlInt(uintptr(lockFd), unix.F_SETFL, unix.O_RDWR); err != nil {
		closeErr := unix.Close(lockFd)

		return nil, errors.Join(
			wrapErr(err, "log_lock_failed", "configure log lock file flags"),
			closeErr,
		)
	}

	lockFile := os.NewFile(uintptr(lockFd), filepath.Join(parentFile.Name(), lockName))

	return lockFile, nil
}

func openOrCreateActiveFile(parentFile *os.File, path string, baseName string) (*os.File, error) {
	parentFd := int(parentFile.Fd())

	fd, openErr := unix.Openat(
		parentFd,
		baseName,
		unix.O_CREAT|unix.O_EXCL|unix.O_APPEND|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK,
		0o600,
	)
	if openErr == nil {
		return configureActiveFD(fd, path)
	}

	if !errors.Is(openErr, unix.EEXIST) && !errors.Is(openErr, fs.ErrExist) {
		if errors.Is(openErr, unix.ELOOP) {
			return nil, wrapErr(ErrLogPathNotRegular, "log_path_not_regular", "open log file")
		}

		return nil, wrapErr(openErr, "log_open_failed", "create log file")
	}

	return openExisting(parentFile, path, baseName, nil)
}

func configureActiveFD(fd int, path string) (*os.File, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		closeErr := unix.Close(fd)

		return nil, errors.Join(
			wrapErr(err, "log_open_failed", "inspect active log file"),
			closeErr,
		)
	}

	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		closeErr := unix.Close(fd)

		return nil, errors.Join(
			wrapErr(ErrLogPathNotRegular, "log_path_not_regular", "inspect active log file"),
			closeErr,
		)
	}

	if fs.FileMode(stat.Mode).Perm() != logFileMode {
		if err := unix.Fchmod(fd, 0o600); err != nil {
			closeErr := unix.Close(fd)

			return nil, errors.Join(
				wrapErr(err, "log_open_failed", "set active log file permissions"),
				closeErr,
			)
		}
	}

	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFL, unix.O_APPEND|unix.O_RDWR); err != nil {
		closeErr := unix.Close(fd)

		return nil, errors.Join(
			wrapErr(err, "log_open_failed", "configure active log file flags"),
			closeErr,
		)
	}

	return os.NewFile(uintptr(fd), path), nil
}

func openExisting(
	parentFile *os.File,
	path string, baseName string,
	expectedStat *unix.Stat_t,
) (*os.File, error) {
	parentFd := int(parentFile.Fd())

	var pathStat unix.Stat_t

	statErr := unix.Fstatat(parentFd, baseName, &pathStat, unix.AT_SYMLINK_NOFOLLOW)
	if statErr != nil {
		return nil, wrapErr(statErr, "log_open_failed", "inspect existing log file before open")
	}

	if pathStat.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, wrapErr(
			ErrLogPathNotRegular,
			"log_path_not_regular",
			"inspect existing log file",
		)
	}

	fd, err := unix.Openat(
		parentFd,
		baseName,
		unix.O_APPEND|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK,
		0,
	)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, wrapErr(ErrLogPathNotRegular, "log_path_not_regular", "open log file")
		}

		return nil, wrapErr(err, "log_open_failed", "open log file")
	}

	file, err := configureActiveFD(fd, path)
	if err != nil {
		return nil, err
	}

	if expectedStat != nil {
		var fileStat unix.Stat_t
		if err := unix.Fstat(fd, &fileStat); err != nil {
			closeErr := file.Close()

			return nil, errors.Join(
				wrapErr(err, "log_open_failed", "inspect open log file"),
				closeErr,
			)
		}

		if fileStat.Dev != expectedStat.Dev || fileStat.Ino != expectedStat.Ino {
			closeErr := file.Close()

			return nil, errors.Join(
				wrapErr(ErrLogPathChanged, "log_path_changed", "inspect open log file"),
				closeErr,
			)
		}
	}

	return file, nil
}

func newSink(file sinkFile) *Sink {
	sink := &Sink{
		path:      "",
		baseName:  "",
		parentDir: nil,
		file:      file,
		lockFile:  nil,
		rotation:  nil,
		logger:    zerolog.Logger{},
		failures: writeFailures{
			first:          nil,
			last:           nil,
			count:          0,
			dropped:        0,
			failing:        false,
			lastNoticeTime: time.Time{},
			fallback:       os.Stderr,
		},
		closeErr: nil,
		closed:   false,
	}
	sink.level.set(zerolog.InfoLevel)
	sink.logger = newGatedLogger(sink, &sink.level)

	return sink
}

func newGatedLogger(writer zerolog.LevelWriter, gate *levelGate) zerolog.Logger {
	return zerolog.New(writer).
		Level(zerolog.TraceLevel).
		Sample(gate).
		Hook(timestampHook{})
}

func (s *Sink) Logger() zerolog.Logger {
	return s.logger
}

// SetLevel changes the level for every logger obtained from the sink, including ones derived
// before the call.
func (s *Sink) SetLevel(level zerolog.Level) {
	s.level.set(level)
}

func (s *Sink) Level() zerolog.Level {
	return s.level.get()
}

// WriteLevel drops records below the sink's current level, then writes them like Write.
func (s *Sink) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	if !s.level.allows(level) {
		return len(p), nil
	}

	return s.Write(p)
}

func (s *Sink) Write(p []byte) (int, error) {
	if !validJSONEvent(p) {
		err := wrapErr(ErrLogInvalidRecord, "log_write_failed", "invalid or partial JSON log event")

		s.mu.Lock()
		s.failures.record(err)
		s.mu.Unlock()

		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		s.failures.record(wrapErr(os.ErrClosed, "log_write_failed", "write to closed log sink"))

		return len(p), nil
	}

	written, err := s.writeEvent(p)
	if err != nil {
		err = wrapErr(err, "log_write_failed", "write log event")
		s.failures.record(err)
	}

	if !written {
		s.failures.noteDropped(s.displayPath(), err)

		return len(p), nil
	}

	s.failures.noteRecovered(s.displayPath())

	return len(p), nil
}

func (s *Sink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		if s.failures.count > 0 {
			return errors.Join(s.closeErr, s.failures.err())
		}

		return s.closeErr
	}

	s.closed = true

	var fileCloseErr error

	if s.file != nil {
		if err := s.file.Close(); err != nil {
			fileCloseErr = wrapErr(err, "log_close_failed", "close log file")
		}
	}

	var lockCloseErr error

	if s.lockFile != nil {
		if err := s.lockFile.Close(); err != nil {
			lockCloseErr = wrapErr(err, "log_lock_failed", "close log lock file")
		}
	}

	var parentCloseErr error

	if s.parentDir != nil {
		if err := s.parentDir.Close(); err != nil {
			parentCloseErr = wrapErr(err, "log_close_failed", "close pinned parent directory")
		}
	}

	s.closeErr = errors.Join(s.failures.err(), fileCloseErr, lockCloseErr, parentCloseErr)
	s.failures.reset()

	return s.closeErr
}

func (s *Sink) displayPath() string {
	if s.path != "" {
		return s.path
	}

	return "log sink"
}

func (g *levelGate) Sample(level zerolog.Level) bool {
	return g.allows(level)
}

func (g *levelGate) allows(level zerolog.Level) bool {
	current := g.get()

	return current != zerolog.Disabled && level >= current
}

func (g *levelGate) set(level zerolog.Level) {
	g.value.Store(int32(level))
}

func (g *levelGate) get() zerolog.Level {
	//nolint:gosec // G115: the value was stored from a zerolog.Level, so it fits in int8.
	return zerolog.Level(g.value.Load())
}

func (f *writeFailures) record(err error) {
	if f.first == nil {
		f.first = err
	}

	f.last = err
	f.count++
}

// noteDropped tells the fallback writer that the log file stopped taking records, so a daemon whose
// log file is broken still reports it, for example to the journal.
func (f *writeFailures) noteDropped(path string, err error) {
	f.dropped++
	f.failing = true

	if !f.noticeDue() {
		return
	}

	f.notify(fmt.Sprintf(
		"sesh: writing %s failed, %d log records dropped: %v\n",
		path,
		f.dropped,
		err,
	))
}

// noteRecovered reports recovery under the same interval as failures, so writes that alternate
// between failing and succeeding do not print a notice pair each time.
func (f *writeFailures) noteRecovered(path string) {
	if !f.failing || !f.noticeDue() {
		return
	}

	f.notify(fmt.Sprintf(
		"sesh: writing %s recovered after dropping %d log records\n",
		path,
		f.dropped,
	))

	f.failing = false
	f.dropped = 0
}

func (f *writeFailures) noticeDue() bool {
	now := time.Now()
	if !f.lastNoticeTime.IsZero() && now.Sub(f.lastNoticeTime) < failureNoticeInterval {
		return false
	}

	f.lastNoticeTime = now

	return true
}

func (f *writeFailures) notify(message string) {
	if f.fallback == nil {
		return
	}

	// The fallback is the last place a log failure can be reported; a failure to write it has
	// nowhere else to go.
	_, _ = io.WriteString(f.fallback, message)
}

func (f *writeFailures) reset() {
	f.first = nil
	f.last = nil
	f.count = 0
}

func (f *writeFailures) err() error {
	if f.count <= 1 {
		return f.first
	}

	return errors.Join(f.first, f.last)
}

func validJSONEvent(p []byte) bool {
	if len(p) < 3 || p[len(p)-1] != '\n' {
		return false
	}

	trimmed := bytes.TrimSpace(p)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}

	return json.Valid(trimmed)
}
