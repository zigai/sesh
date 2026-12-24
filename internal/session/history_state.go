//go:build linux || darwin

package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/samber/oops"
	"golang.org/x/sys/unix"

	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/privatefs"
	"github.com/zigai/sesh/internal/strictjson"
)

const CurrentHistoryVersion = 3

const (
	maxHistoryFileSize     = 1 << 20
	maxSwitchHistory       = 1024
	maxRemoteSwitchHistory = 1024
	maxAgentViewHistory    = 512
	maxPopupHeights        = 16
)

var (
	ErrEmptyStatePath        = errors.New("history path is empty")
	ErrNilStateUpdate        = errors.New("state update is nil")
	ErrNilState              = errors.New("state is nil")
	ErrInvalidHistoryVersion = errors.New("invalid history version")
	ErrHistoryOversized      = errors.New("history file oversized")
	ErrUncertain             = errors.New("history publication durability uncertain")
	ErrDuplicateHistoryEntry = errors.New("duplicate history entry")
	ErrHistoryBoundExceeded  = errors.New("history bound exceeded")
	ErrInvalidSessionKey     = errors.New("invalid session key")
)

type HistoryVersionError struct {
	Version int
}

type SwitchHistoryEntry struct {
	Session        HistoryIdentity `json:"session"`
	LastSwitchUnix int64           `json:"lastSwitch"`
}

type RemoteSwitchHistoryEntry struct {
	Session        HistoryIdentity `json:"session"`
	LastSwitchUnix int64           `json:"lastSwitch"`
}

type AgentViewHistoryEntry struct {
	Session          HistoryIdentity `json:"session"`
	PaneID           string          `json:"paneId"`
	ViewedAtUnixNano int64           `json:"viewedAt"`
}

// PopupHeight is the popup height, in terminal rows, that showed every row of a display mode
// without scrolling the last time the picker ran in it.
type PopupHeight struct {
	Mode   string `json:"mode"`
	Height int    `json:"height"`
}

type KeyAssignment struct {
	Session ShortcutIdentity `json:"session"`
	Key     string           `json:"key"`
}

type State struct {
	Version             int                        `json:"version"`
	SwitchHistory       []SwitchHistoryEntry       `json:"switchHistory"`
	RemoteSwitchHistory []RemoteSwitchHistoryEntry `json:"remoteSwitchHistory"`
	AgentViewHistory    []AgentViewHistoryEntry    `json:"agentViewHistory"`
	LastAutosaveUnix    int64                      `json:"lastAutosaveTimestamp"`
	PopupDisplayMode    string                     `json:"popupDisplayMode"`
	SessionKeys         []KeyAssignment            `json:"sessionKeys"`
	PopupHeights        []PopupHeight              `json:"popupHeights"`
}

// HistoryStore reads and writes the history file at one path. Save and Update hold an exclusive
// lock file beside it and publish by atomic rename. An error that wraps ErrUncertain means the new
// state was renamed into place but may not be durable.
type HistoryStore struct {
	path  string
	fault func(phase string) error
}

type StateUpdate func(*State)

// historyFile is the stored form of State. A key assignment stores its session as a
// HistoryIdentity whose socket and repository source are empty.
type historyFile struct {
	Version             int                        `json:"version"`
	SwitchHistory       []SwitchHistoryEntry       `json:"switchHistory"`
	RemoteSwitchHistory []RemoteSwitchHistoryEntry `json:"remoteSwitchHistory"`
	AgentViewHistory    []AgentViewHistoryEntry    `json:"agentViewHistory"`
	LastAutosaveUnix    int64                      `json:"lastAutosaveTimestamp"`
	PopupDisplayMode    string                     `json:"popupDisplayMode"`
	SessionKeys         []storedKeyAssignment      `json:"sessionKeys"`
	PopupHeights        []PopupHeight              `json:"popupHeights"`
}

type storedKeyAssignment struct {
	Session HistoryIdentity `json:"session"`
	Key     string          `json:"key"`
}

func NewHistoryStore(path string) HistoryStore {
	return HistoryStore{path: path, fault: nil}
}

func (s *State) Validate() error {
	if s == nil {
		return ErrNilState
	}

	if s.Version != CurrentHistoryVersion {
		return ErrInvalidHistoryVersion
	}

	if len(s.SwitchHistory) > maxSwitchHistory ||
		len(s.RemoteSwitchHistory) > maxRemoteSwitchHistory {
		return errors.Join(strictjson.ErrInvalid, ErrHistoryBoundExceeded)
	}

	if len(s.AgentViewHistory) > maxAgentViewHistory {
		return errors.Join(strictjson.ErrInvalid, ErrHistoryBoundExceeded)
	}

	if s.LastAutosaveUnix < 0 || !utf8.ValidString(s.PopupDisplayMode) {
		return strictjson.ErrInvalid
	}

	if err := validateSwitchHistory(s.SwitchHistory); err != nil {
		return err
	}

	if err := validateRemoteSwitchHistory(s.RemoteSwitchHistory); err != nil {
		return err
	}

	if err := validateAgentViewHistory(s.AgentViewHistory); err != nil {
		return err
	}

	if err := validateSessionKeys(s.SessionKeys); err != nil {
		return err
	}

	return validatePopupHeights(s.PopupHeights)
}

// Load returns the default state when the history file or its directory does not exist.
func (s HistoryStore) Load() (*State, error) {
	if s.path == "" {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "load_history").
			Wrap(ErrEmptyStatePath)
	}

	dirPath, fileName, err := validatePath(s.path)
	if err != nil {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "load_history").
			Wrap(err)
	}

	dir, err := openHistoryDir(dirPath, false)
	if err != nil {
		if isPureNotExist(err) {
			return defaultState(), nil
		}

		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "load_history").
			Wrap(err)
	}

	state, loadErr := s.loadStateFromDir(dir, fileName)

	closeErr := dir.Close()
	if closeErr != nil {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "load_history").
			Wrap(errors.Join(loadErr, closeErr))
	}

	if loadErr != nil {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "load_history").
			Wrap(loadErr)
	}

	return state, nil
}

// Save replaces the history file with current. It refuses to overwrite a file that does not load.
func (s HistoryStore) Save(ctx context.Context, current *State) error {
	if err := ctx.Err(); err != nil {
		return oops.In("session").Code("history_failed").With("operation", "save_history").Wrap(err)
	}

	if s.path == "" {
		return oops.In("session").
			Code("history_failed").
			With("operation", "save_history").
			Wrap(ErrEmptyStatePath)
	}

	if current == nil {
		return oops.In("session").
			Code("history_failed").
			With("operation", "save_history").
			Wrap(ErrNilState)
	}

	if err := current.Validate(); err != nil {
		return oops.In("session").Code("history_failed").With("operation", "save_history").Wrap(err)
	}

	dirPath, fileName, err := validatePath(s.path)
	if err != nil {
		return oops.In("session").Code("history_failed").With("operation", "save_history").Wrap(err)
	}

	dir, err := openHistoryDir(dirPath, true)
	if err != nil {
		return oops.In("session").Code("history_failed").With("operation", "save_history").Wrap(err)
	}

	lockName := fileName + ".lock"
	lockFile, err := dir.Lock(ctx, lockName)
	if err != nil {
		closeErr := dir.Close()

		return oops.In("session").
			Code("history_failed").
			With("operation", "save_history").
			Wrap(errors.Join(err, closeErr))
	}

	if err := ctx.Err(); err != nil {
		cleanupErr := errors.Join(lockFile.Close(), dir.Close())

		return oops.In("session").
			Code("history_failed").
			With("operation", "save_history").
			Wrap(errors.Join(err, cleanupErr))
	}

	_, saveErr := s.loadStateFromDir(dir, fileName)
	if saveErr == nil {
		saveErr = s.saveStateToDir(ctx, dir, fileName, current)
	}

	lockCloseErr := lockFile.Close()
	dirCloseErr := dir.Close()

	cleanupErr := errors.Join(lockCloseErr, dirCloseErr)
	if saveErr != nil {
		return oops.In("session").
			Code("history_failed").
			With("operation", "save_history").
			Wrap(errors.Join(saveErr, cleanupErr))
	}

	if cleanupErr != nil {
		return oops.In("session").
			Code("history_failed").
			With("operation", "save_history").
			Wrap(errors.Join(ErrUncertain, cleanupErr))
	}

	return nil
}

// Update applies update to a copy of the stored state and saves the result, both under the lock,
// and returns the saved state.
func (s HistoryStore) Update(ctx context.Context, update StateUpdate) (*State, error) {
	if err := ctx.Err(); err != nil {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "update_history").
			Wrap(err)
	}

	if s.path == "" {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "update_history").
			Wrap(ErrEmptyStatePath)
	}

	if update == nil {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "update_history").
			Wrap(ErrNilStateUpdate)
	}

	dirPath, fileName, err := validatePath(s.path)
	if err != nil {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "update_history").
			Wrap(err)
	}

	dir, err := openHistoryDir(dirPath, true)
	if err != nil {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "update_history").
			Wrap(err)
	}

	lockName := fileName + ".lock"
	lockFile, err := dir.Lock(ctx, lockName)
	if err != nil {
		closeErr := dir.Close()

		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "update_history").
			Wrap(errors.Join(err, closeErr))
	}

	if err := ctx.Err(); err != nil {
		cleanupErr := errors.Join(lockFile.Close(), dir.Close())

		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "update_history").
			Wrap(errors.Join(err, cleanupErr))
	}

	mutated, updateErr := s.executeStateUpdate(ctx, dir, fileName, update)
	lockCloseErr := lockFile.Close()
	dirCloseErr := dir.Close()

	cleanupErr := errors.Join(lockCloseErr, dirCloseErr)
	if updateErr != nil {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "update_history").
			Wrap(errors.Join(updateErr, cleanupErr))
	}

	if cleanupErr != nil {
		return nil, oops.In("session").
			Code("history_failed").
			With("operation", "update_history").
			Wrap(errors.Join(ErrUncertain, cleanupErr))
	}

	return mutated, nil
}

func (e *HistoryVersionError) Error() string {
	return fmt.Sprintf("history version %d, want %d", e.Version, CurrentHistoryVersion)
}

func (e *HistoryVersionError) Unwrap() error {
	return ErrInvalidHistoryVersion
}

func (s HistoryStore) executeStateUpdate(
	ctx context.Context,
	dir *privatefs.Dir,
	fileName string,
	update StateUpdate,
) (*State, error) {
	current, loadErr := s.loadStateFromDir(dir, fileName)
	if loadErr != nil {
		return nil, loadErr
	}

	mutated := cloneState(current)
	update(mutated)
	mutated.Version = CurrentHistoryVersion

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("history update canceled: %w", err)
	}

	if err := mutated.Validate(); err != nil {
		return nil, err
	}

	if err := s.saveStateToDir(ctx, dir, fileName, mutated); err != nil {
		return nil, err
	}

	return mutated, nil
}

func (s HistoryStore) loadStateFromDir(dir *privatefs.Dir, fileName string) (*State, error) {
	data, err := dir.Read(fileName, maxHistoryFileSize)
	if err != nil {
		if isPureNotExist(err) {
			return defaultState(), nil
		}

		if errors.Is(err, privatefs.ErrLimit) {
			return nil, errors.Join(ErrHistoryOversized, err)
		}

		return nil, fmt.Errorf("read history file: %w", err)
	}

	state, err := decodeState(data)
	if err != nil {
		return nil, err
	}

	if err := state.Validate(); err != nil {
		return nil, err
	}

	return &state, nil
}

func encodeState(current *State) ([]byte, error) {
	toWrite := historyFile{
		Version:             CurrentHistoryVersion,
		SwitchHistory:       cloneSwitchHistory(current.SwitchHistory),
		RemoteSwitchHistory: cloneRemoteSwitchHistory(current.RemoteSwitchHistory),
		AgentViewHistory:    cloneAgentViewHistory(current.AgentViewHistory),
		LastAutosaveUnix:    current.LastAutosaveUnix,
		PopupDisplayMode:    current.PopupDisplayMode,
		SessionKeys:         make([]storedKeyAssignment, 0, len(current.SessionKeys)),
		PopupHeights:        slices.Clone(current.PopupHeights),
	}

	for _, entry := range current.SessionKeys {
		toWrite.SessionKeys = append(toWrite.SessionKeys, storedKeyAssignment{
			Session: HistoryIdentity{
				Origin:           entry.Session.Origin,
				ConnectionID:     entry.Session.ConnectionID,
				Socket:           "",
				RepositorySource: "",
				Name:             entry.Session.Name,
			},
			Key: entry.Key,
		})
	}

	if toWrite.PopupHeights == nil {
		toWrite.PopupHeights = []PopupHeight{}
	}

	if toWrite.SwitchHistory == nil {
		toWrite.SwitchHistory = []SwitchHistoryEntry{}
	}

	if toWrite.RemoteSwitchHistory == nil {
		toWrite.RemoteSwitchHistory = []RemoteSwitchHistoryEntry{}
	}

	if toWrite.AgentViewHistory == nil {
		toWrite.AgentViewHistory = []AgentViewHistoryEntry{}
	}

	data, err := json.MarshalIndent(toWrite, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding state: %w", err)
	}

	if int64(len(data)) > maxHistoryFileSize {
		return nil, ErrHistoryOversized
	}

	return data, nil
}

func (s HistoryStore) saveStateToDir(
	ctx context.Context,
	dir *privatefs.Dir,
	fileName string,
	current *State,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context check: %w", err)
	}

	data, err := encodeState(current)
	if err != nil {
		return err
	}

	tempName := fmt.Sprintf(".%s.tmp.%d.%d", fileName, os.Getpid(), time.Now().UnixNano())
	if err := s.writeTempState(dir, tempName, data); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		removeErr := dir.Remove(tempName)
		return errors.Join(fmt.Errorf("context canceled: %w", err), removeErr)
	}

	return s.publishTempState(ctx, dir, tempName, fileName)
}

func (s HistoryStore) publishTempState(
	ctx context.Context,
	dir *privatefs.Dir,
	tempName string, fileName string,
) error {
	if s.fault != nil {
		if fault := s.fault("rename"); fault != nil {
			removeErr := dir.Remove(tempName)
			return errors.Join(fault, removeErr)
		}
	}

	if err := ctx.Err(); err != nil {
		return errors.Join(err, dir.Remove(tempName))
	}

	if err := dir.Rename(tempName, dir, fileName); err != nil {
		removeErr := dir.Remove(tempName)
		return errors.Join(fmt.Errorf("rename history file: %w", err), removeErr)
	}

	if s.fault != nil {
		if fault := s.fault("sync_dir"); fault != nil {
			return errors.Join(ErrUncertain, fault)
		}
	}

	if err := dir.Sync(); err != nil {
		return errors.Join(ErrUncertain, err)
	}

	return nil
}

func (s HistoryStore) writeTempState(dir *privatefs.Dir, tempName string, data []byte) error {
	tempFile, err := dir.File(tempName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return fmt.Errorf("create temp history file: %w", err)
	}

	cleanup := func() error {
		closeErr := tempFile.Close()
		removeErr := dir.Remove(tempName)

		return errors.Join(closeErr, removeErr)
	}

	if s.fault != nil {
		if fault := s.fault("write"); fault != nil {
			return errors.Join(fault, cleanup())
		}
	}

	if _, err := tempFile.Write(data); err != nil {
		return errors.Join(fmt.Errorf("write temp history file: %w", err), cleanup())
	}

	if s.fault != nil {
		if fault := s.fault("sync_file"); fault != nil {
			return errors.Join(fault, cleanup())
		}
	}

	if err := tempFile.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync temp history file: %w", err), cleanup())
	}

	if s.fault != nil {
		if fault := s.fault("close_file"); fault != nil {
			return errors.Join(fault, cleanup())
		}
	}

	if err := tempFile.Close(); err != nil {
		removeErr := dir.Remove(tempName)
		return errors.Join(fmt.Errorf("close temp history file: %w", err), removeErr)
	}

	return nil
}

func validatePath(path string) (string, string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", "", privatefs.ErrUnsafe
	}

	dirPath := filepath.Dir(path)
	fileName := filepath.Base(path)

	if fileName == "." || fileName == ".." || fileName == "" {
		return "", "", privatefs.ErrUnsafe
	}

	return dirPath, fileName, nil
}

func decodeState(data []byte) (State, error) {
	stored, err := strictjson.Decode[historyFile](data)
	if err == nil {
		if stored.Version != CurrentHistoryVersion {
			return State{}, &HistoryVersionError{Version: stored.Version}
		}

		return decodedState(stored)
	}

	var header struct {
		Version *int `json:"version"`
	}

	if headerErr := json.Unmarshal(data, &header); headerErr == nil &&
		header.Version != nil && *header.Version != CurrentHistoryVersion {
		return State{}, &HistoryVersionError{Version: *header.Version}
	}

	return State{}, errors.Join(strictjson.ErrInvalid, err)
}

func decodedState(stored historyFile) (State, error) {
	keys := make([]KeyAssignment, 0, len(stored.SessionKeys))

	for _, entry := range stored.SessionKeys {
		if err := entry.Session.Validate(); err != nil {
			return State{}, errors.Join(strictjson.ErrInvalid, err)
		}

		if entry.Session.Socket != "" || entry.Session.RepositorySource != "" {
			return State{}, errors.Join(strictjson.ErrInvalid, ErrInvalidSessionKey)
		}

		keys = append(
			keys,
			KeyAssignment{Session: entry.Session.ShortcutIdentity(), Key: entry.Key},
		)
	}

	return State{
		Version:             stored.Version,
		SwitchHistory:       stored.SwitchHistory,
		RemoteSwitchHistory: stored.RemoteSwitchHistory,
		AgentViewHistory:    stored.AgentViewHistory,
		LastAutosaveUnix:    stored.LastAutosaveUnix,
		PopupDisplayMode:    stored.PopupDisplayMode,
		SessionKeys:         keys,
		PopupHeights:        stored.PopupHeights,
	}, nil
}

func defaultState() *State {
	return &State{
		Version:             CurrentHistoryVersion,
		SwitchHistory:       []SwitchHistoryEntry{},
		RemoteSwitchHistory: []RemoteSwitchHistoryEntry{},
		AgentViewHistory:    []AgentViewHistoryEntry{},
		LastAutosaveUnix:    0,
		PopupDisplayMode:    "",
		SessionKeys:         []KeyAssignment{},
		PopupHeights:        []PopupHeight{},
	}
}

func isPureNotExist(err error) bool {
	return onlySessionError(err, os.ErrNotExist)
}

func onlySessionError(err error, target error) bool {
	if err == nil {
		return false
	}

	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}

		for _, cause := range causes {
			if !onlySessionError(cause, target) {
				return false
			}
		}

		return true
	}

	if cause := errors.Unwrap(err); cause != nil {
		return onlySessionError(cause, target)
	}

	return errors.Is(err, target)
}

func openHistoryDir(dirPath string, create bool) (*privatefs.Dir, error) {
	if !filepath.IsAbs(dirPath) || filepath.Clean(dirPath) != dirPath || dirPath == "/" {
		return nil, privatefs.ErrUnsafe
	}

	if create {
		d, err := privatefs.Ensure(dirPath)
		if err != nil {
			return nil, fmt.Errorf("ensure private history dir: %w", err)
		}

		return d, nil
	}

	d, err := privatefs.Open(dirPath, false)
	if err != nil {
		return nil, fmt.Errorf("open private history dir: %w", err)
	}

	return d, nil
}

func (s *State) RecordSwitch(ident HistoryIdentity) {
	if ident.Name == "" {
		return
	}

	now := time.Now().Unix()

	for index := range s.SwitchHistory {
		if s.SwitchHistory[index].Session == ident {
			s.SwitchHistory[index].LastSwitchUnix = now
			return
		}
	}

	s.SwitchHistory = append(s.SwitchHistory, SwitchHistoryEntry{
		Session:        ident,
		LastSwitchUnix: now,
	})

	if len(s.SwitchHistory) > maxSwitchHistory {
		oldest := 0
		for index := 1; index < len(s.SwitchHistory); index++ {
			if s.SwitchHistory[index].LastSwitchUnix < s.SwitchHistory[oldest].LastSwitchUnix {
				oldest = index
			}
		}

		s.SwitchHistory = slices.Delete(s.SwitchHistory, oldest, oldest+1)
	}
}

func (s *State) LastSwitchUnix(ident HistoryIdentity) int64 {
	if ident.Name == "" {
		return 0
	}

	for _, entry := range s.SwitchHistory {
		if entry.Session == ident {
			return entry.LastSwitchUnix
		}
	}

	for _, entry := range s.RemoteSwitchHistory {
		if entry.Session == ident {
			return entry.LastSwitchUnix
		}
	}

	return 0
}

func (s *State) RecordRemoteSwitch(ident HistoryIdentity) {
	if ident.Name == "" {
		return
	}

	now := time.Now().Unix()

	for index := range s.RemoteSwitchHistory {
		if s.RemoteSwitchHistory[index].Session == ident {
			s.RemoteSwitchHistory[index].LastSwitchUnix = now
			s.RecordSwitch(ident)

			return
		}
	}

	s.RemoteSwitchHistory = append(s.RemoteSwitchHistory, RemoteSwitchHistoryEntry{
		Session:        ident,
		LastSwitchUnix: now,
	})

	if len(s.RemoteSwitchHistory) > maxRemoteSwitchHistory {
		oldest := 0
		for index := 1; index < len(s.RemoteSwitchHistory); index++ {
			if s.RemoteSwitchHistory[index].LastSwitchUnix < s.RemoteSwitchHistory[oldest].LastSwitchUnix {
				oldest = index
			}
		}

		s.RemoteSwitchHistory = slices.Delete(s.RemoteSwitchHistory, oldest, oldest+1)
	}

	s.RecordSwitch(ident)
}

func (s *State) LastRemoteSwitchUnix(ident HistoryIdentity) int64 {
	if ident.Name == "" {
		return 0
	}

	for _, entry := range s.RemoteSwitchHistory {
		if entry.Session == ident {
			return entry.LastSwitchUnix
		}
	}

	return 0
}

func (s *State) RecordAgentView(ident HistoryIdentity, paneID string) {
	s.RecordAgentViewAt(ident, paneID, time.Now())
}

func (s *State) RecordAgentViewAt(ident HistoryIdentity, paneID string, viewedAt time.Time) {
	if ident.Name == "" || paneID == "" || viewedAt.IsZero() {
		return
	}

	timestamp := viewedAt.UnixNano()

	for index := range s.AgentViewHistory {
		entry := &s.AgentViewHistory[index]
		if entry.Session == ident && entry.PaneID == paneID {
			if timestamp > entry.ViewedAtUnixNano {
				entry.ViewedAtUnixNano = timestamp
			}

			return
		}
	}

	s.AgentViewHistory = append(s.AgentViewHistory, AgentViewHistoryEntry{
		Session:          ident,
		PaneID:           paneID,
		ViewedAtUnixNano: timestamp,
	})

	if len(s.AgentViewHistory) > maxAgentViewHistory {
		oldest := 0
		for index := 1; index < len(s.AgentViewHistory); index++ {
			if s.AgentViewHistory[index].ViewedAtUnixNano < s.AgentViewHistory[oldest].ViewedAtUnixNano {
				oldest = index
			}
		}

		s.AgentViewHistory = slices.Delete(s.AgentViewHistory, oldest, oldest+1)
	}
}

func (s *State) LastAgentViewUnixNano(ident HistoryIdentity, paneID string) int64 {
	if ident.Name == "" || paneID == "" {
		return 0
	}

	for _, entry := range s.AgentViewHistory {
		if entry.Session == ident && entry.PaneID == paneID {
			return entry.ViewedAtUnixNano
		}
	}

	return 0
}

func (s *State) DeleteSession(ident HistoryIdentity) {
	if ident.Name == "" {
		return
	}

	s.SwitchHistory = slices.DeleteFunc(s.SwitchHistory, func(entry SwitchHistoryEntry) bool {
		return entry.Session == ident
	})

	s.RemoteSwitchHistory = slices.DeleteFunc(
		s.RemoteSwitchHistory,
		func(entry RemoteSwitchHistoryEntry) bool {
			return entry.Session == ident
		},
	)

	s.AgentViewHistory = slices.DeleteFunc(
		s.AgentViewHistory,
		func(entry AgentViewHistoryEntry) bool {
			return entry.Session == ident
		},
	)
}

func (s *State) RenameSession(oldIdent HistoryIdentity, newIdent HistoryIdentity) {
	if oldIdent.Name == "" || newIdent.Name == "" || oldIdent == newIdent {
		return
	}

	s.renameSwitchHistory(oldIdent, newIdent)
	s.renameRemoteSwitchHistory(oldIdent, newIdent)
	s.renameAgentViewHistory(oldIdent, newIdent)

	oldShortcut, newShortcut := oldIdent.ShortcutIdentity(), newIdent.ShortcutIdentity()
	s.SessionKeys = slices.DeleteFunc(s.SessionKeys, func(entry KeyAssignment) bool {
		return entry.Session == newShortcut
	})

	for index := range s.SessionKeys {
		entry := &s.SessionKeys[index]
		if entry.Session == oldShortcut {
			entry.Session = newShortcut
		}
	}
}

func (s *State) SessionKey(ident ShortcutIdentity) (string, bool) {
	for _, entry := range s.SessionKeys {
		if entry.Session == ident {
			return entry.Key, true
		}
	}

	return "", false
}

func cloneState(s *State) *State {
	if s == nil {
		return nil
	}

	return &State{
		Version:             s.Version,
		SwitchHistory:       cloneSwitchHistory(s.SwitchHistory),
		RemoteSwitchHistory: cloneRemoteSwitchHistory(s.RemoteSwitchHistory),
		AgentViewHistory:    cloneAgentViewHistory(s.AgentViewHistory),
		LastAutosaveUnix:    s.LastAutosaveUnix,
		PopupDisplayMode:    s.PopupDisplayMode,
		SessionKeys:         slices.Clone(s.SessionKeys),
		PopupHeights:        slices.Clone(s.PopupHeights),
	}
}

func cloneSwitchHistory(in []SwitchHistoryEntry) []SwitchHistoryEntry {
	if in == nil {
		return nil
	}

	out := make([]SwitchHistoryEntry, len(in))
	copy(out, in)

	return out
}

func cloneRemoteSwitchHistory(in []RemoteSwitchHistoryEntry) []RemoteSwitchHistoryEntry {
	if in == nil {
		return nil
	}

	out := make([]RemoteSwitchHistoryEntry, len(in))
	copy(out, in)

	return out
}

func cloneAgentViewHistory(in []AgentViewHistoryEntry) []AgentViewHistoryEntry {
	if in == nil {
		return nil
	}

	out := make([]AgentViewHistoryEntry, len(in))
	copy(out, in)

	return out
}

func validateSwitchHistory(entries []SwitchHistoryEntry) error {
	seenSwitch := make(map[HistoryIdentity]struct{}, len(entries))

	for _, entry := range entries {
		if err := entry.Session.Validate(); err != nil {
			return errors.Join(strictjson.ErrInvalid, err)
		}

		if entry.LastSwitchUnix < 0 {
			return strictjson.ErrInvalid
		}

		if _, exists := seenSwitch[entry.Session]; exists {
			return errors.Join(strictjson.ErrInvalid, ErrDuplicateHistoryEntry)
		}

		seenSwitch[entry.Session] = struct{}{}
	}

	return nil
}

func validateRemoteSwitchHistory(entries []RemoteSwitchHistoryEntry) error {
	seenRemote := make(map[HistoryIdentity]struct{}, len(entries))

	for _, entry := range entries {
		if err := entry.Session.Validate(); err != nil {
			return errors.Join(strictjson.ErrInvalid, err)
		}

		if entry.LastSwitchUnix < 0 {
			return strictjson.ErrInvalid
		}

		if _, exists := seenRemote[entry.Session]; exists {
			return errors.Join(strictjson.ErrInvalid, ErrDuplicateHistoryEntry)
		}

		seenRemote[entry.Session] = struct{}{}
	}

	return nil
}

func validateAgentViewHistory(entries []AgentViewHistoryEntry) error {
	type agentKey struct {
		session HistoryIdentity
		paneID  string
	}

	seenAgent := make(map[agentKey]struct{}, len(entries))

	for _, entry := range entries {
		if err := entry.Session.Validate(); err != nil {
			return errors.Join(strictjson.ErrInvalid, err)
		}

		if entry.PaneID == "" || !utf8.ValidString(entry.PaneID) || entry.ViewedAtUnixNano < 0 {
			return strictjson.ErrInvalid
		}

		k := agentKey{session: entry.Session, paneID: entry.PaneID}
		if _, exists := seenAgent[k]; exists {
			return errors.Join(strictjson.ErrInvalid, ErrDuplicateHistoryEntry)
		}

		seenAgent[k] = struct{}{}
	}

	return nil
}

func validatePopupHeights(entries []PopupHeight) error {
	if len(entries) > maxPopupHeights {
		return errors.Join(strictjson.ErrInvalid, ErrHistoryBoundExceeded)
	}

	seen := make(map[string]struct{}, len(entries))

	for _, entry := range entries {
		if entry.Mode == "" || !utf8.ValidString(entry.Mode) || entry.Height <= 0 {
			return strictjson.ErrInvalid
		}

		if _, exists := seen[entry.Mode]; exists {
			return errors.Join(strictjson.ErrInvalid, ErrDuplicateHistoryEntry)
		}

		seen[entry.Mode] = struct{}{}
	}

	return nil
}

func (s *State) SetPopupHeight(mode string, height int) {
	for index := range s.PopupHeights {
		if s.PopupHeights[index].Mode == mode {
			s.PopupHeights[index].Height = height

			return
		}
	}

	s.PopupHeights = append(s.PopupHeights, PopupHeight{Mode: mode, Height: height})
}

func (s *State) PopupHeight(mode string) int {
	for _, entry := range s.PopupHeights {
		if entry.Mode == mode {
			return entry.Height
		}
	}

	return 0
}

func (s *State) renameSwitchHistory(oldIdent HistoryIdentity, newIdent HistoryIdentity) {
	kept := make([]SwitchHistoryEntry, 0, len(s.SwitchHistory))
	positions := make(map[HistoryIdentity]int, len(s.SwitchHistory))

	for _, entry := range s.SwitchHistory {
		if entry.Session == oldIdent {
			entry.Session = newIdent
		}

		if idx, exists := positions[entry.Session]; exists {
			if entry.LastSwitchUnix > kept[idx].LastSwitchUnix {
				kept[idx].LastSwitchUnix = entry.LastSwitchUnix
			}

			continue
		}

		positions[entry.Session] = len(kept)
		kept = append(kept, entry)
	}

	s.SwitchHistory = kept
}

func (s *State) renameRemoteSwitchHistory(oldIdent HistoryIdentity, newIdent HistoryIdentity) {
	kept := make([]RemoteSwitchHistoryEntry, 0, len(s.RemoteSwitchHistory))
	positions := make(map[HistoryIdentity]int, len(s.RemoteSwitchHistory))

	for _, entry := range s.RemoteSwitchHistory {
		if entry.Session == oldIdent {
			entry.Session = newIdent
		}

		if idx, exists := positions[entry.Session]; exists {
			if entry.LastSwitchUnix > kept[idx].LastSwitchUnix {
				kept[idx].LastSwitchUnix = entry.LastSwitchUnix
			}

			continue
		}

		positions[entry.Session] = len(kept)
		kept = append(kept, entry)
	}

	s.RemoteSwitchHistory = kept
}

func (s *State) renameAgentViewHistory(oldIdent HistoryIdentity, newIdent HistoryIdentity) {
	type agentKey struct {
		session HistoryIdentity
		paneID  string
	}

	kept := make([]AgentViewHistoryEntry, 0, len(s.AgentViewHistory))
	positions := make(map[agentKey]int, len(s.AgentViewHistory))

	for _, entry := range s.AgentViewHistory {
		if entry.Session == oldIdent {
			entry.Session = newIdent
		}

		key := agentKey{session: entry.Session, paneID: entry.PaneID}
		if idx, exists := positions[key]; exists {
			if entry.ViewedAtUnixNano > kept[idx].ViewedAtUnixNano {
				kept[idx].ViewedAtUnixNano = entry.ViewedAtUnixNano
			}

			continue
		}

		positions[key] = len(kept)
		kept = append(kept, entry)
	}

	s.AgentViewHistory = kept
}

func validateSessionKeys(entries []KeyAssignment) error {
	seenSessions := make(map[ShortcutIdentity]struct{}, len(entries))
	seenKeys := make(map[string]struct{}, len(entries))

	for _, entry := range entries {
		if err := validateShortcutIdentity(entry.Session); err != nil {
			return errors.Join(strictjson.ErrInvalid, err)
		}

		if !config.ValidSessionKey(entry.Key) {
			return errors.Join(strictjson.ErrInvalid, ErrInvalidSessionKey)
		}

		if _, exists := seenSessions[entry.Session]; exists {
			return errors.Join(strictjson.ErrInvalid, ErrDuplicateHistoryEntry)
		}

		if _, exists := seenKeys[entry.Key]; exists {
			return errors.Join(strictjson.ErrInvalid, ErrDuplicateHistoryEntry)
		}

		seenSessions[entry.Session] = struct{}{}
		seenKeys[entry.Key] = struct{}{}
	}

	return nil
}
