//go:build linux || darwin

package picker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const sessionNamesFile = "sesh-session-names.json"

type sessionNameStamp struct {
	Inode    uint64 `json:"inode"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"`
}

type storedSessionName struct {
	Offset   int64            `json:"offset"`
	Name     string           `json:"name"`
	HasInfo  bool             `json:"hasInfo"`
	Skipping bool             `json:"skipping"`
	Stamp    sessionNameStamp `json:"stamp"`
}

func newSessionNameStamp(info os.FileInfo) sessionNameStamp {
	stamp := sessionNameStamp{
		Inode:    0,
		Size:     info.Size(),
		Modified: info.ModTime().UnixNano(),
	}

	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.Inode = stat.Ino
	}

	return stamp
}

func sessionNamesPath() string {
	// The store only saves disk work, so it is kept only in a memory-backed runtime directory.
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}

	return filepath.Join(dir, sessionNamesFile)
}

func loadSessionNames(path string) map[string]sessionNameState {
	if path == "" {
		return nil
	}

	// An unreadable store only costs a full read of each transcript.
	encoded, err := os.ReadFile(path)
	if err != nil {
		return nil
	}

	var stored map[string]storedSessionName
	if json.Unmarshal(encoded, &stored) != nil {
		return nil
	}

	// Every open still reads what was appended to a transcript since, so a stored name cannot go
	// stale.
	cache := make(map[string]sessionNameState, len(stored))
	for transcript, entry := range stored {
		cache[transcript] = sessionNameState{
			offset:   entry.Offset,
			name:     entry.Name,
			hasInfo:  entry.HasInfo,
			skipping: entry.Skipping,
			stamp:    entry.Stamp,
			stamped:  true,
		}
	}

	return cache
}

func saveSessionNames(path string, cache map[string]sessionNameState) error {
	if path == "" {
		return nil
	}

	stored := make(map[string]storedSessionName, len(cache))
	for transcript, state := range cache {
		if state.stamped {
			stored[transcript] = storedSessionName{
				Offset:   state.offset,
				Name:     state.name,
				HasInfo:  state.hasInfo,
				Skipping: state.skipping,
				Stamp:    state.stamp,
			}
		}
	}

	encoded, err := json.Marshal(stored)
	if err != nil {
		return err
	}

	return writeAtomicTempFile(path, sessionNamesFile+".*", encoded)
}

func writeAtomicTempFile(path string, pattern string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return stableTempFileError("create temp file", err)
	}

	tempPath := file.Name()

	_, writeErr := file.Write(data)
	closeErr := file.Close()

	if err := errors.Join(
		stableTempFileError("write temp file", writeErr),
		stableTempFileError("close temp file", closeErr),
	); err != nil {
		_ = os.Remove(tempPath)

		return err
	}

	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)

		return stableTempFileError("rename temp file", err)
	}

	return nil
}

func stableTempFileError(step string, err error) error {
	if err == nil {
		return nil
	}

	if pathErr, ok := errors.AsType[*os.PathError](err); ok {
		return fmt.Errorf("%s: %w", step, pathErr.Err)
	}

	if linkErr, ok := errors.AsType[*os.LinkError](err); ok {
		return fmt.Errorf("%s: %w", step, linkErr.Err)
	}

	return fmt.Errorf("%s: %w", step, err)
}
