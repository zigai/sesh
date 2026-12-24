package inbox

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/samber/oops"
	"golang.org/x/sys/unix"

	"github.com/zigai/sesh/internal/privatefs"
	"github.com/zigai/sesh/internal/strictjson"
)

const (
	Version = 1

	maxFileBytes = 1 << 20
	maxEntries   = 4096
)

var (
	ErrPath      = errors.New("inbox state path must be absolute and clean")
	ErrVersion   = errors.New("unsupported inbox state version")
	ErrInvalid   = errors.New("inbox state is inconsistent")
	ErrTooBig    = errors.New("inbox state exceeds its size limit")
	ErrUncertain = errors.New("inbox state publication durability uncertain")
	ErrNilUpdate = errors.New("inbox state update is nil")
)

type Snooze struct {
	Key           string `json:"key"`
	UntilUnix     int64  `json:"until"`
	SnoozedAtUnix int64  `json:"since"`
}

type Unseen struct {
	Key        string `json:"key"`
	AtUnixNano int64  `json:"at"`
}

type State struct {
	Version int      `json:"version"`
	Snoozes []Snooze `json:"snoozes"`
	Unseen  []Unseen `json:"unseen"`
}

// Store updates hold an exclusive lock, so concurrent sesh processes never lose each other's changes.
type Store struct {
	path string
}

func NewStore(path string) Store {
	return Store{path: path}
}

func (s Snooze) Timed() bool {
	return s.UntilUnix != 0
}

func (s *State) FindSnooze(key string) (Snooze, bool) {
	for _, snooze := range s.Snoozes {
		if snooze.Key == key {
			return snooze, true
		}
	}

	return Snooze{Key: "", UntilUnix: 0, SnoozedAtUnix: 0}, false
}

func (s *State) PutSnooze(snooze Snooze) {
	s.RemoveSnooze(snooze.Key)
	s.Snoozes = append(
		withoutOldest(s.Snoozes, func(entry Snooze) int64 { return entry.SnoozedAtUnix }),
		snooze,
	)
}

func (s *State) RemoveSnooze(key string) {
	s.Snoozes = slices.DeleteFunc(s.Snoozes, func(snooze Snooze) bool { return snooze.Key == key })
}

func (s *State) FindUnseen(key string) (Unseen, bool) {
	for _, mark := range s.Unseen {
		if mark.Key == key {
			return mark, true
		}
	}

	return Unseen{Key: "", AtUnixNano: 0}, false
}

func (s *State) MarkUnseen(key string, at time.Time) {
	s.RemoveUnseen(key)
	s.Unseen = append(
		withoutOldest(s.Unseen, func(mark Unseen) int64 { return mark.AtUnixNano }),
		Unseen{Key: key, AtUnixNano: at.UnixNano()},
	)
}

func (s *State) RemoveUnseen(key string) {
	s.Unseen = slices.DeleteFunc(s.Unseen, func(mark Unseen) bool { return mark.Key == key })
}

func (s *State) Expire(now time.Time) {
	s.Snoozes = slices.DeleteFunc(
		s.Snoozes,
		func(snooze Snooze) bool { return snooze.Timed() && snooze.UntilUnix <= now.Unix() },
	)
}

func (s Store) Load(ctx context.Context) (State, error) {
	dir, name, err := s.open(false)
	if errors.Is(err, os.ErrNotExist) {
		return emptyState(), nil
	}

	if err != nil {
		return State{}, storeError("load_inbox", err)
	}

	state, err := read(dir, name)

	return state, storeError("load_inbox", errors.Join(err, dir.Close(), ctx.Err()))
}

func (s Store) Update(ctx context.Context, change func(*State) error) (State, error) {
	if change == nil {
		return State{}, storeError("update_inbox", ErrNilUpdate)
	}

	dir, name, err := s.open(true)
	if err != nil {
		return State{}, storeError("update_inbox", err)
	}

	lock, err := dir.Lock(ctx, name+".lock")
	if err != nil {
		return State{}, storeError("update_inbox", errors.Join(err, dir.Close()))
	}

	state, err := update(ctx, dir, name, change)

	cleanupErr := errors.Join(lock.Close(), dir.Close())
	if err == nil && cleanupErr != nil {
		err = errors.Join(ErrUncertain, cleanupErr)
	} else if err != nil {
		err = errors.Join(err, cleanupErr)
	}

	return state, storeError("update_inbox", err)
}

func (s Store) open(create bool) (*privatefs.Dir, string, error) {
	if !filepath.IsAbs(s.path) || filepath.Clean(s.path) != s.path {
		return nil, "", ErrPath
	}

	if create {
		dir, err := privatefs.Ensure(filepath.Dir(s.path))

		return dir, filepath.Base(s.path), err
	}

	dir, err := privatefs.Open(filepath.Dir(s.path), false)

	return dir, filepath.Base(s.path), err
}

func update(
	ctx context.Context,
	dir *privatefs.Dir,
	name string,
	change func(*State) error,
) (State, error) {
	state, err := read(dir, name)
	if err != nil {
		return State{}, err
	}

	if err := change(&state); err != nil {
		return State{}, err
	}

	state.Version = Version
	if err := state.validate(); err != nil {
		return State{}, err
	}

	if err := ctx.Err(); err != nil {
		return State{}, fmt.Errorf("inbox state update canceled: %w", err)
	}

	return state, write(dir, name, state)
}

func read(dir *privatefs.Dir, name string) (State, error) {
	data, err := dir.Read(name, maxFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return emptyState(), nil
	}

	if errors.Is(err, privatefs.ErrLimit) {
		return State{}, errors.Join(ErrTooBig, err)
	}

	if err != nil {
		return State{}, fmt.Errorf("read inbox state: %w", err)
	}

	state, err := strictjson.Decode[State](data)
	if err != nil {
		return State{}, errors.Join(ErrInvalid, err)
	}

	err = state.validate()

	return state, err
}

func write(dir *privatefs.Dir, name string, state State) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode inbox state: %w", err)
	}

	if len(data) > maxFileBytes {
		return ErrTooBig
	}

	temp := fmt.Sprintf(".%s.tmp.%d.%d", name, os.Getpid(), time.Now().UnixNano())

	file, err := dir.File(temp, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return fmt.Errorf("create temporary inbox state: %w", err)
	}

	_, writeErr := file.Write(data)
	syncErr := file.Sync()

	if err := errors.Join(writeErr, syncErr, file.Close()); err != nil {
		return errors.Join(fmt.Errorf("write temporary inbox state: %w", err), dir.Remove(temp))
	}

	if err := dir.Rename(temp, dir, name); err != nil {
		return errors.Join(fmt.Errorf("publish inbox state: %w", err), dir.Remove(temp))
	}

	if err := dir.Sync(); err != nil {
		return errors.Join(ErrUncertain, err)
	}

	return nil
}

func (s *State) validate() error {
	if s.Version != Version {
		return ErrVersion
	}

	if len(s.Snoozes) > maxEntries || len(s.Unseen) > maxEntries || !s.validSnoozes() ||
		!s.validUnseen() {
		return ErrInvalid
	}

	return nil
}

func (s *State) validSnoozes() bool {
	keys := make(map[string]bool, len(s.Snoozes))

	for _, snooze := range s.Snoozes {
		if snooze.Key == "" || keys[snooze.Key] || snooze.UntilUnix < 0 ||
			snooze.SnoozedAtUnix <= 0 {
			return false
		}

		keys[snooze.Key] = true
	}

	return true
}

func (s *State) validUnseen() bool {
	keys := make(map[string]bool, len(s.Unseen))

	for _, mark := range s.Unseen {
		if mark.Key == "" || keys[mark.Key] || mark.AtUnixNano <= 0 {
			return false
		}

		keys[mark.Key] = true
	}

	return true
}

func withoutOldest[T any](entries []T, age func(T) int64) []T {
	excess := len(entries) - maxEntries + 1
	if excess <= 0 {
		return entries
	}

	byAge := make([]int, len(entries))
	for i := range byAge {
		byAge[i] = i
	}

	slices.SortStableFunc(
		byAge,
		func(a, b int) int { return cmp.Compare(age(entries[a]), age(entries[b])) },
	)

	evicted := make([]bool, len(entries))
	for _, i := range byAge[:excess] {
		evicted[i] = true
	}

	kept := make([]T, 0, len(entries)-excess)

	for i, entry := range entries {
		if !evicted[i] {
			kept = append(kept, entry)
		}
	}

	return kept
}

func emptyState() State {
	return State{Version: Version, Snoozes: []Snooze{}, Unseen: []Unseen{}}
}

func storeError(operation string, err error) error {
	if err == nil {
		return nil
	}

	return oops.In("inbox").Code("inbox_state_failed").With("operation", operation).Wrap(err)
}
