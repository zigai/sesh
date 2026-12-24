//go:build linux || darwin

package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"pgregory.net/rapid"

	"github.com/zigai/sesh/internal/privatefs"
	"github.com/zigai/sesh/internal/strictjson"
)

const historyTestSessionName = "dev"

func TestLoadRejectsEmptyPath(t *testing.T) {
	if _, err := NewHistoryStore("").Load(); !errors.Is(err, ErrEmptyStatePath) {
		t.Fatalf("Load(\"\") error = %v, want ErrEmptyStatePath", err)
	}
}

func TestSaveRejectsEmptyPath(t *testing.T) {
	if err := NewHistoryStore("").Save(
		t.Context(),
		&State{Version: CurrentHistoryVersion},
	); !errors.Is(
		err,
		ErrEmptyStatePath,
	) {
		t.Fatalf("Save(\"\") error = %v, want ErrEmptyStatePath", err)
	}
}

func TestUpdateStatePreservesChangesFromEarlierWriter(t *testing.T) {
	path := testStatePath(t)
	historyStore := NewHistoryStore(path)
	identity := HistoryIdentity{Name: historyTestSessionName}

	if _, err := historyStore.Update(t.Context(), func(current *State) {
		current.RecordAgentView(identity, "%1")
	}); err != nil {
		t.Fatalf("recording agent view: %v", err)
	}

	updated, err := historyStore.Update(t.Context(), func(current *State) {
		current.PopupDisplayMode = "agents"
	})
	if err != nil {
		t.Fatalf("recording display mode: %v", err)
	}

	if updated.LastAgentViewUnixNano(identity, "%1") == 0 {
		t.Fatal("later update erased the earlier agent view")
	}

	if updated.PopupDisplayMode != "agents" {
		t.Fatalf("PopupDisplayMode = %q, want agents", updated.PopupDisplayMode)
	}
}

func TestUpdateStateSerializesConcurrentWriters(t *testing.T) {
	path := testStatePath(t)
	historyStore := NewHistoryStore(path)
	start := make(chan struct{})
	errorsCh := make(chan error, 2)

	var ready sync.WaitGroup
	ready.Add(2)

	go func() {
		ready.Done()
		<-start

		_, err := historyStore.Update(t.Context(), func(current *State) {
			current.RecordSwitch(HistoryIdentity{Name: historyTestSessionName})
		})
		errorsCh <- err
	}()
	go func() {
		ready.Done()
		<-start

		_, err := historyStore.Update(t.Context(), func(current *State) {
			current.PopupDisplayMode = "agents"
		})
		errorsCh <- err
	}()

	ready.Wait()
	close(start)

	for range 2 {
		if err := <-errorsCh; err != nil {
			t.Fatalf("concurrent Update() error = %v", err)
		}
	}

	updated, err := historyStore.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if updated.LastSwitchUnix(HistoryIdentity{Name: historyTestSessionName}) == 0 {
		t.Fatal("missing switch history for dev")
	}

	if updated.PopupDisplayMode != "agents" {
		t.Fatalf("PopupDisplayMode = %q, want agents", updated.PopupDisplayMode)
	}
}

func TestUpdateStatePreservesGeneratedSwitchHistory(t *testing.T) {
	root := testStateDir(t)
	iteration := 0

	rapid.Check(t, func(rt *rapid.T) {
		switches := rapid.MapOfN(
			rapid.StringMatching(`[a-z][a-z0-9]{0,11}`),
			rapid.Int64Range(1, 1<<40),
			0,
			24,
		).Draw(rt, "switches")
		mode := rapid.SampledFrom([]string{"sesh", "agents"}).Draw(rt, "mode")
		historyStore := NewHistoryStore(filepath.Join(root, strconv.Itoa(iteration)+".json"))
		iteration++

		entries := make([]SwitchHistoryEntry, 0, len(switches))
		for name, lastSwitch := range switches {
			entries = append(entries, SwitchHistoryEntry{
				Session:        HistoryIdentity{Name: name},
				LastSwitchUnix: lastSwitch,
			})
		}

		if err := historyStore.Save(
			t.Context(),
			&State{Version: CurrentHistoryVersion, SwitchHistory: entries},
		); err != nil {
			rt.Fatalf("Save() error = %v", err)
		}

		updated, err := historyStore.Update(t.Context(), func(current *State) {
			current.PopupDisplayMode = mode
		})
		if err != nil {
			rt.Fatalf("Update() error = %v", err)
		}

		for name, wantSwitch := range switches {
			if gotSwitch := updated.LastSwitchUnix(
				HistoryIdentity{Name: name},
			); gotSwitch != wantSwitch {
				rt.Fatalf("GetLastSwitch(%q) = %d, want %d", name, gotSwitch, wantSwitch)
			}
		}

		if updated.PopupDisplayMode != mode {
			rt.Fatalf("PopupDisplayMode = %q, want %q", updated.PopupDisplayMode, mode)
		}
	})
}

func TestUpdateStateRejectsNilMutation(t *testing.T) {
	historyStore := NewHistoryStore(testStatePath(t))

	_, err := historyStore.Update(t.Context(), nil)
	if !errors.Is(err, ErrNilStateUpdate) {
		t.Fatalf("Update() error = %v, want ErrNilStateUpdate", err)
	}
}

func TestStateSwitchHistory(t *testing.T) {
	st := &State{
		Version: CurrentHistoryVersion,
	}

	before := time.Now().Unix()

	ident := HistoryIdentity{Name: "session1"}
	st.RecordSwitch(ident)

	lastSwitch := st.LastSwitchUnix(ident)
	if lastSwitch < before {
		t.Error("Switch timestamp should be >= current time")
	}

	if st.LastSwitchUnix(HistoryIdentity{Name: "nonexistent"}) != 0 {
		t.Error("Non-existent session should return 0")
	}
}

func TestStateRemoteSwitchHistoryUsesStructuredIdentity(t *testing.T) {
	st := &State{}
	first := HistoryIdentity{Origin: "ssh", ConnectionID: "a", Name: "b:c"}
	second := HistoryIdentity{Origin: "ssh", ConnectionID: "a:b", Name: "c"}

	st.RecordRemoteSwitch(first)

	if st.LastRemoteSwitchUnix(first) == 0 {
		t.Fatal("recorded remote switch was not found")
	}

	if st.LastRemoteSwitchUnix(second) != 0 {
		t.Fatal("distinct structured remote identity collided")
	}
}

func TestStateAgentViewHistoryUsesSessionAndPaneIdentity(t *testing.T) {
	st := &State{}
	local := HistoryIdentity{Name: historyTestSessionName}
	remote := HistoryIdentity{Origin: "ssh", ConnectionID: "work", Name: historyTestSessionName}

	st.RecordAgentView(local, "%7")

	if st.LastAgentViewUnixNano(local, "%7") == 0 {
		t.Fatal("recorded agent view was not found")
	}

	if st.LastAgentViewUnixNano(local, "%8") != 0 || st.LastAgentViewUnixNano(remote, "%7") != 0 {
		t.Fatal("distinct agent view identity collided")
	}
}

func TestStateAgentViewAcknowledgesObservedTimestamp(t *testing.T) {
	st := &State{}
	ident := HistoryIdentity{Name: historyTestSessionName}

	st.RecordAgentViewAt(ident, "%7", time.Unix(0, 123))
	st.RecordAgentViewAt(ident, "%7", time.Unix(0, 456))
	st.RecordAgentViewAt(ident, "%7", time.Unix(0, 123))

	if got := st.LastAgentViewUnixNano(ident, "%7"); got != 456 {
		t.Fatalf("GetLastAgentView() = %d, want 456", got)
	}

	if len(st.AgentViewHistory) != 1 {
		t.Fatalf("agent view history contains %d entries, want 1", len(st.AgentViewHistory))
	}
}

func TestStateAgentViewIgnoresEmptyIdentityPaneAndTimestamp(t *testing.T) {
	st := &State{}
	ident := HistoryIdentity{Name: historyTestSessionName}

	st.RecordAgentViewAt(HistoryIdentity{}, "%7", time.Unix(0, 123))
	st.RecordAgentViewAt(ident, "", time.Unix(0, 123))
	st.RecordAgentViewAt(ident, "%7", time.Time{})

	if len(st.AgentViewHistory) != 0 {
		t.Fatalf("agent view history contains %d entries, want 0", len(st.AgentViewHistory))
	}
}

func TestAgentViewAcknowledgmentPreservesNewerPersistedTimestamp(t *testing.T) {
	path := testStatePath(t)
	ident := HistoryIdentity{Name: historyTestSessionName}
	historyStore := NewHistoryStore(path)

	if _, err := historyStore.Update(t.Context(), func(current *State) {
		current.RecordAgentViewAt(ident, "%7", time.Unix(0, 456))
	}); err != nil {
		t.Fatalf("recording newer agent view: %v", err)
	}

	if _, err := historyStore.Update(t.Context(), func(current *State) {
		current.RecordAgentViewAt(ident, "%7", time.Unix(0, 123))
	}); err != nil {
		t.Fatalf("recording earlier agent view: %v", err)
	}

	loaded, err := historyStore.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if got := loaded.LastAgentViewUnixNano(ident, "%7"); got != 456 {
		t.Fatalf("persisted agent view timestamp = %d, want 456", got)
	}
}

func TestStateRenameSession(t *testing.T) {
	st := &State{
		SwitchHistory: []SwitchHistoryEntry{
			{Session: HistoryIdentity{Name: "old"}, LastSwitchUnix: 123},
		},
		AgentViewHistory: []AgentViewHistoryEntry{{
			Session:          HistoryIdentity{Name: "old"},
			PaneID:           "%7",
			ViewedAtUnixNano: 456,
		}},
	}
	oldIdent := HistoryIdentity{Name: "old"}
	newIdent := HistoryIdentity{Name: "new"}
	st.RenameSession(oldIdent, newIdent)

	if st.LastSwitchUnix(oldIdent) != 0 || st.LastSwitchUnix(newIdent) != 123 {
		t.Error("switch history should move to the new session name")
	}

	if got := st.LastAgentViewUnixNano(HistoryIdentity{Name: "new"}, "%7"); got != 456 {
		t.Fatalf("agent view history after rename = %d, want 456", got)
	}
}

func TestStateDeleteSession(t *testing.T) {
	st := &State{
		SwitchHistory: []SwitchHistoryEntry{
			{Session: HistoryIdentity{Name: historyTestSessionName}, LastSwitchUnix: 123},
			{Session: HistoryIdentity{Name: "keep"}, LastSwitchUnix: 456},
		},
		AgentViewHistory: []AgentViewHistoryEntry{
			{
				Session:          HistoryIdentity{Name: historyTestSessionName},
				PaneID:           "%7",
				ViewedAtUnixNano: 789,
			},
			{Session: HistoryIdentity{Name: "keep"}, PaneID: "%8", ViewedAtUnixNano: 999},
		},
	}
	st.DeleteSession(HistoryIdentity{Name: historyTestSessionName})

	if st.LastSwitchUnix(HistoryIdentity{Name: historyTestSessionName}) != 0 {
		t.Fatal("dev switch history was not removed")
	}

	if st.LastSwitchUnix(HistoryIdentity{Name: "keep"}) != 456 {
		t.Fatalf("unrelated state changed: %#v", st)
	}

	if got := st.LastAgentViewUnixNano(
		HistoryIdentity{Name: historyTestSessionName},
		"%7",
	); got != 0 {
		t.Fatalf("deleted agent view history = %d, want 0", got)
	}

	if got := st.LastAgentViewUnixNano(HistoryIdentity{Name: "keep"}, "%8"); got != 999 {
		t.Fatalf("unrelated agent view history = %d, want 999", got)
	}
}

func TestSaveAndLoad(t *testing.T) {
	path := testStatePath(t)
	st := &State{
		Version: CurrentHistoryVersion,
		SwitchHistory: []SwitchHistoryEntry{
			{Session: HistoryIdentity{Name: "session1"}, LastSwitchUnix: 1234567890},
		},
		RemoteSwitchHistory: []RemoteSwitchHistoryEntry{
			{
				Session: HistoryIdentity{
					Origin:       "ssh",
					ConnectionID: "work",
					Name:         historyTestSessionName,
				},
				LastSwitchUnix: 1234567891,
			},
		},
		AgentViewHistory: []AgentViewHistoryEntry{{
			Session:          HistoryIdentity{Name: "session1"},
			PaneID:           "%7",
			ViewedAtUnixNano: 1234567892,
		}},
		PopupDisplayMode: "agents",
	}

	if err := NewHistoryStore(path).Save(t.Context(), st); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loadedState, err := NewHistoryStore(path).Load()
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if loadedState.LastSwitchUnix(HistoryIdentity{Name: "session1"}) != 1234567890 {
		t.Error("Switch history should match after load")
	}

	if loadedState.PopupDisplayMode != "agents" {
		t.Fatalf("PopupDisplayMode = %q, want agents", loadedState.PopupDisplayMode)
	}

	remoteIdentity := HistoryIdentity{
		Origin:       "ssh",
		ConnectionID: "work",
		Name:         historyTestSessionName,
	}
	if loadedState.LastRemoteSwitchUnix(remoteIdentity) != 1234567891 {
		t.Error("Remote switch history should match after load")
	}

	if got := loadedState.LastAgentViewUnixNano(
		HistoryIdentity{Name: "session1"},
		"%7",
	); got != 1234567892 {
		t.Fatalf("agent view history after load = %d, want 1234567892", got)
	}
}

func TestLoadMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing_dir", "state.json")

	st, err := NewHistoryStore(path).Load()
	if err != nil {
		t.Fatalf("Load should not fail for missing file: %v", err)
	}

	if len(st.SwitchHistory) != 0 {
		t.Error("Missing file should return empty state")
	}
}

func TestStatePrunesOldestSwitchWhenExceedingBound(t *testing.T) {
	st := &State{}

	for i := range maxSwitchHistory + 5 {
		st.RecordSwitch(HistoryIdentity{
			Name: "session-" + strconv.Itoa(i),
		})
	}

	if len(st.SwitchHistory) > maxSwitchHistory {
		t.Fatalf(
			"SwitchHistory length %d exceeded bound %d",
			len(st.SwitchHistory),
			maxSwitchHistory,
		)
	}
}

func TestLoadRejectsOversizedFile(t *testing.T) {
	path := filepath.Join(testStateDir(t), "oversized.json")

	data := make([]byte, maxHistoryFileSize+100)
	for i := range data {
		data[i] = ' '
	}

	data[0] = '{'
	data[len(data)-1] = '}'

	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("writing oversized file: %v", err)
	}

	_, err := NewHistoryStore(path).Load()
	if err == nil {
		t.Fatal("Load() expected error on oversized file, got nil")
	}

	if !errors.Is(err, ErrHistoryOversized) && !errors.Is(err, privatefs.ErrUnsafe) {
		t.Fatalf("expected ErrHistoryOversized or ErrUnsafe, got %v", err)
	}
}

func TestLoadRejectsSymlink(t *testing.T) {
	dir := testStateDir(t)
	targetPath := filepath.Join(dir, "real_state.json")
	linkPath := filepath.Join(dir, "symlink_state.json")

	st := &State{
		Version: CurrentHistoryVersion,
	}
	if err := NewHistoryStore(targetPath).Save(t.Context(), st); err != nil {
		t.Fatalf("saving target state: %v", err)
	}

	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	_, err := NewHistoryStore(linkPath).Load()
	if err == nil {
		t.Fatal("Load() expected error on symlinked state file, got nil")
	}

	if !errors.Is(err, privatefs.ErrUnsafe) && !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected rejection of symlink, got %v", err)
	}
}

func TestLoadRejectsInvalidVersion(t *testing.T) {
	path := filepath.Join(testStateDir(t), "state.json")

	data := []byte(
		`{"version": 999, "switchHistory": [], "remoteSwitchHistory": [], "agentViewHistory": [], ` +
			`"lastAutosaveTimestamp": 0, "popupDisplayMode": ""}`,
	)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("writing invalid version: %v", err)
	}

	_, err := NewHistoryStore(path).Load()
	if err == nil {
		t.Fatal("Load() expected error on invalid version, got nil")
	}

	if !errors.Is(err, ErrInvalidHistoryVersion) {
		t.Fatalf("expected ErrInvalidHistoryVersion, got %v", err)
	}
}

func testStateDir(t *testing.T) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "history")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	return dir
}

func testStatePath(t *testing.T) string {
	t.Helper()

	return filepath.Join(testStateDir(t), "state.json")
}

func TestLoadStateNeverMutatesDirectoryPermissions(t *testing.T) {
	parent := t.TempDir()

	unsafeDir := filepath.Join(parent, "unsafe_history")
	if err := os.Mkdir(unsafeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	statePath := filepath.Join(unsafeDir, "state.json")

	_, err := NewHistoryStore(statePath).Load()
	if err == nil {
		t.Fatal("expected error reading from unsafe 0755 directory, got nil")
	}

	if !errors.Is(err, privatefs.ErrUnsafe) {
		t.Fatalf("expected privatefs.ErrUnsafe, got: %v", err)
	}

	fi, statErr := os.Stat(unsafeDir)
	if statErr != nil {
		t.Fatal(statErr)
	}

	if mode := fi.Mode().Perm(); mode != 0o755 {
		t.Fatalf("Load mutated directory mode to %o, want preserved %o", mode, 0o755)
	}
}

func TestSaveStateRejectsUnsafeDirectoryWithoutChmod(t *testing.T) {
	parent := t.TempDir()

	unsafeDir := filepath.Join(parent, "unsafe_history")
	if err := os.Mkdir(unsafeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	statePath := filepath.Join(unsafeDir, "state.json")
	st := &State{Version: CurrentHistoryVersion}

	err := NewHistoryStore(statePath).Save(t.Context(), st)
	if err == nil {
		t.Fatal("expected error saving to unsafe 0755 directory, got nil")
	}

	if !errors.Is(err, privatefs.ErrUnsafe) {
		t.Fatalf("expected privatefs.ErrUnsafe, got: %v", err)
	}

	fi, statErr := os.Stat(unsafeDir)
	if statErr != nil {
		t.Fatal(statErr)
	}

	if mode := fi.Mode().Perm(); mode != 0o755 {
		t.Fatalf("Save mutated directory mode to %o, want preserved %o", mode, 0o755)
	}
}

func TestLoadRejectsMissingVersionAndDuplicateFields(t *testing.T) {
	dir := testStateDir(t)

	missingVerPath := filepath.Join(dir, "missing_ver.json")
	if err := os.WriteFile(
		missingVerPath,
		[]byte(
			`{"switchHistory":[],"remoteSwitchHistory":[],"agentViewHistory":[],`+
				`"lastAutosaveTimestamp":0,"popupDisplayMode":"","sessionKeys":[],"popupHeights":[]}`,
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := NewHistoryStore(missingVerPath).Load(); !errors.Is(err, strictjson.ErrInvalid) {
		t.Fatalf("missing version err = %v, want strictjson.ErrInvalid", err)
	}

	unknownFieldPath := filepath.Join(dir, "unknown_field.json")
	if err := os.WriteFile(
		unknownFieldPath,
		[]byte(
			`{"version":3,"switchHistory":[],"remoteSwitchHistory":[],"agentViewHistory":[],`+
				`"lastAutosaveTimestamp":0,"popupDisplayMode":"","sessionKeys":[],"popupHeights":[],"extraField":123}`,
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := NewHistoryStore(unknownFieldPath).Load(); !errors.Is(err, strictjson.ErrInvalid) {
		t.Fatalf("unknown field err = %v, want strictjson.ErrInvalid", err)
	}

	dupSwitchPath := filepath.Join(dir, "dup_switch.json")
	if err := os.WriteFile(
		dupSwitchPath,
		[]byte(
			`{"version":3,"switchHistory":[`+
				`{"session":{"origin":"","connectionId":"","socket":"","repositorySource":"",`+
				`"name":"dev"},"lastSwitch":1},`+
				`{"session":{"origin":"","connectionId":"","socket":"","repositorySource":"",`+
				`"name":"dev"},"lastSwitch":2}],`+
				`"remoteSwitchHistory":[],"agentViewHistory":[],"lastAutosaveTimestamp":0,`+
				`"popupDisplayMode":"","sessionKeys":[],"popupHeights":[]}`,
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := NewHistoryStore(dupSwitchPath).Load(); !errors.Is(err, strictjson.ErrInvalid) {
		t.Fatalf("duplicate switch entry err = %v, want strictjson.ErrInvalid", err)
	}
}

func TestCrossSocketSameNameIsolation(t *testing.T) {
	st := &State{
		Version: CurrentHistoryVersion,
	}

	first := HistoryIdentity{Socket: "/tmp/tmux-1000/one", Name: "shared"}
	second := HistoryIdentity{Socket: "/tmp/tmux-1000/two", Name: "shared"}

	st.RecordSwitch(first)

	if st.LastSwitchUnix(first) == 0 {
		t.Fatal("recorded switch for first socket not found")
	}

	if st.LastSwitchUnix(second) != 0 {
		t.Fatal("switch on first socket bled into second socket")
	}

	localDefault := HistoryIdentity{Name: "shared"}
	if st.LastSwitchUnix(localDefault) != 0 {
		t.Fatal("GetLastSwitch matched socket-bound session without socket identity")
	}

	st.DeleteSession(localDefault)

	if st.LastSwitchUnix(first) == 0 {
		t.Fatal("DeleteSession(localDefault) cross-deleted socket-bound session")
	}

	st.RenameSession(localDefault, HistoryIdentity{Name: "renamed"})

	if st.LastSwitchUnix(first) == 0 {
		t.Fatal("RenameSession(localDefault) cross-renamed socket-bound session")
	}

	st.RenameSession(first, HistoryIdentity{Socket: "/tmp/tmux-1000/one", Name: "renamed"})

	if st.LastSwitchUnix(first) != 0 {
		t.Fatal("old socket identity still present after rename")
	}

	renamed := HistoryIdentity{Socket: "/tmp/tmux-1000/one", Name: "renamed"}
	if st.LastSwitchUnix(renamed) == 0 {
		t.Fatal("renamed socket identity not found")
	}
}

func TestSavePreservesUnsafeAndCorruptHistory(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "fifo", "corrupt"} {
		t.Run(kind, func(t *testing.T) {
			dir := testAtomicStateDir(t)
			path := filepath.Join(dir, "state.json")
			target := filepath.Join(dir, "unrelated")

			original := []byte("unrelated contents")
			if err := os.WriteFile(target, original, 0o600); err != nil {
				t.Fatal(err)
			}

			makeUnsafeHistoryEntry(t, kind, path, target)

			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}

			if err := NewHistoryStore(path).Save(t.Context(), defaultState()); err == nil {
				t.Fatal("unsafe or corrupt history replaced")
			}

			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("history source replaced: %v", err)
			}

			data, err := os.ReadFile(target)
			if err != nil || !bytes.Equal(data, original) {
				t.Fatalf("unrelated contents changed: %v", err)
			}
		})
	}
}

func TestHistoryCancellationAtPublicationPreservesCommittedState(t *testing.T) {
	path := filepath.Join(testAtomicStateDir(t), "state.json")
	if err := NewHistoryStore(path).Save(t.Context(), defaultState()); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	historyStore := NewHistoryStore(path)
	historyStore.fault = func(phase string) error {
		if phase == "rename" {
			cancel()
		}

		return nil
	}

	result, err := historyStore.Update(
		ctx,
		func(s *State) { s.RecordSwitch(HistoryIdentity{Name: "uncommitted"}) },
	)
	if !errors.Is(err, context.Canceled) || result != nil || errors.Is(err, ErrUncertain) {
		t.Fatalf("publication outcome: %+v, %v", result, err)
	}

	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("canceled publication changed committed data: %v", err)
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 2 {
		t.Fatalf("temporary history leaked: %v, %d", err, len(entries))
	}
}

func TestHistoryMissingClassifierRetainsJoinedCleanupFailure(t *testing.T) {
	missing := fmt.Errorf("read history: %w", os.ErrNotExist)
	if !isPureNotExist(missing) {
		t.Fatal("pure missing not recognized")
	}

	mixed := fmt.Errorf("finalize history: %w", errors.Join(missing, io.ErrUnexpectedEOF))
	if isPureNotExist(mixed) {
		t.Fatal("joined cleanup failure hidden")
	}
}

func TestHistoryDoesNotSilentlyDiscardUnrepresentableIdentity(t *testing.T) {
	path := filepath.Join(testAtomicStateDir(t), "state.json")
	historyStore := NewHistoryStore(path)

	result, err := historyStore.Update(
		t.Context(),
		func(s *State) { s.RecordSwitch(HistoryIdentity{Name: "session-\xff"}) },
	)
	if !errors.Is(err, ErrInvalidIdentity) || result != nil {
		t.Fatalf("unrepresentable history was silently discarded: %+v, %v", result, err)
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid history published: %v", err)
	}
}

func TestHistoryRejectsInvalidNestedIdentitiesAndRemoteBounds(t *testing.T) {
	path := filepath.Join(testAtomicStateDir(t), "state.json")

	for _, value := range []string{
		`{"origin":"local","connectionId":"","socket":"","repositorySource":"","name":"dev","extra":1}`,
		`{"origin":"local","connectionId":"","socket":"","repositorySource":"","Name":"dev"}`,
		`{"origin":"local","connectionId":"","socket":"","repositorySource":"","name":"dev","name":"other"}`,
		`null`,
	} {
		data := []byte(
			`{"version":3,"switchHistory":[{"session":` + value + `,"lastSwitch":1}],` +
				`"remoteSwitchHistory":[],"agentViewHistory":[],"lastAutosaveTimestamp":0,` +
				`"popupDisplayMode":"","sessionKeys":[],"popupHeights":[]}`,
		)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}

		if got, err := NewHistoryStore(
			path,
		).Load(); !errors.Is(err, strictjson.ErrInvalid) ||
			got != nil {
			t.Fatalf("invalid identity accepted: %+v, %v", got, err)
		}
	}

	state := defaultState()

	state.RemoteSwitchHistory = make([]RemoteSwitchHistoryEntry, maxRemoteSwitchHistory+1)
	if err := state.Validate(); !errors.Is(err, ErrHistoryBoundExceeded) {
		t.Fatalf("remote bound not enforced: %v", err)
	}
}

func makeUnsafeHistoryEntry(t *testing.T, kind string, path string, target string) {
	t.Helper()

	var err error

	switch kind {
	case "symlink":
		err = os.Symlink(target, path)
	case "hardlink":
		err = os.Link(target, path)
	case "fifo":
		err = unix.Mkfifo(path, 0o600)
	case "corrupt":
		err = os.WriteFile(path, []byte("corrupt recovery source"), 0o600)
	default:
		t.Fatal("unknown fixture kind")
	}

	if err != nil {
		t.Fatal(err)
	}
}

func TestLoadRejectsStateWithoutSessionKeysAsOldVersion(t *testing.T) {
	path := testStatePath(t)

	data := []byte(
		`{"version":1,"switchHistory":[],"remoteSwitchHistory":[],"agentViewHistory":[],` +
			`"lastAutosaveTimestamp":0,"popupDisplayMode":""}`,
	)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("writing state: %v", err)
	}

	if _, err := NewHistoryStore(path).Load(); !errors.Is(err, ErrInvalidHistoryVersion) {
		t.Fatalf("Load() error = %v, want %v", err, ErrInvalidHistoryVersion)
	}
}

func TestSessionKeysSurviveSaveAndLoad(t *testing.T) {
	path := testStatePath(t)
	ident := ShortcutIdentity{Origin: string(OriginLocal), ConnectionID: "", Name: "blog"}

	if _, err := NewHistoryStore(path).Update(t.Context(), func(current *State) {
		current.SessionKeys = []KeyAssignment{{Session: ident, Key: "w"}}
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	saved, err := NewHistoryStore(path).Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if key, ok := saved.SessionKey(ident); !ok || key != "w" {
		t.Fatalf("SessionKey() = %q, %v, want w", key, ok)
	}
}

func TestSessionKeysKeepTheirStoredFormat(t *testing.T) {
	path := testStatePath(t)
	stored := []byte(`{
  "version": 3,
  "switchHistory": [],
  "remoteSwitchHistory": [],
  "agentViewHistory": [],
  "lastAutosaveTimestamp": 0,
  "popupDisplayMode": "",
  "sessionKeys": [
    {
      "session": {
        "origin": "ssh",
        "connectionId": "work",
        "socket": "",
        "repositorySource": "",
        "name": "blog"
      },
      "key": "w"
    }
  ],
  "popupHeights": []
}`)

	if err := os.WriteFile(path, stored, 0o600); err != nil {
		t.Fatal(err)
	}

	historyStore := NewHistoryStore(path)

	updated, err := historyStore.Update(t.Context(), func(*State) {})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	key, ok := updated.SessionKey(
		ShortcutIdentity{Origin: "ssh", ConnectionID: "work", Name: "blog"},
	)
	if !ok || key != "w" {
		t.Fatalf("SessionKey() = %q, %v, want w", key, ok)
	}

	if rewritten, err := os.ReadFile(path); err != nil || !bytes.Equal(rewritten, stored) {
		t.Fatalf("rewritten history = %s, %v, want the stored bytes", rewritten, err)
	}
}

func TestLoadRejectsSessionKeysWithLocationFields(t *testing.T) {
	for name, test := range map[string]struct {
		fields    string
		keyReason bool
	}{
		"socket":            {`"socket":"/tmp/s","repositorySource":"","name":"blog"`, true},
		"repository source": {`"socket":"","repositorySource":"default","name":"blog"`, true},
		"missing socket":    {`"repositorySource":"","name":"blog"`, false},
		"null socket":       {`"socket":null,"repositorySource":"","name":"blog"`, false},
		"missing name":      {`"socket":"","repositorySource":""`, false},
		"unknown member":    {`"socket":"","repositorySource":"","name":"blog","pid":1`, false},
		"duplicate member":  {`"socket":"","socket":"","repositorySource":"","name":"blog"`, false},
	} {
		t.Run(name, func(t *testing.T) {
			path := testStatePath(t)
			data := []byte(
				`{"version":3,"switchHistory":[],"remoteSwitchHistory":[],"agentViewHistory":[],` +
					`"lastAutosaveTimestamp":0,"popupDisplayMode":"","popupHeights":[],` +
					`"sessionKeys":[{"session":{"origin":"local","connectionId":"",` + test.fields +
					`},"key":"w"}]}`,
			)

			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}

			rejected := func(err error) bool {
				return errors.Is(err, strictjson.ErrInvalid) &&
					(!test.keyReason || errors.Is(err, ErrInvalidSessionKey))
			}

			historyStore := NewHistoryStore(path)
			if got, err := historyStore.Load(); !rejected(err) || got != nil {
				t.Fatalf("Load() = %+v, %v, want invalid", got, err)
			}

			if _, err := historyStore.Update(t.Context(), func(*State) {}); !rejected(err) {
				t.Fatalf("Update() error = %v, want invalid", err)
			}

			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, data) {
				t.Fatalf("rejected history changed: %v", err)
			}
		})
	}
}

func TestStateRenameMovesAndDeleteKeepsSessionKeys(t *testing.T) {
	live := HistoryIdentity{
		Origin: string(OriginLocal),
		Socket: "/tmp/tmux-1000/default",
		Name:   "blog",
	}
	st := &State{SessionKeys: []KeyAssignment{
		{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "blog"}, Key: "w"},
		{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "api"}, Key: "a"},
	}}

	renamed := live
	renamed.Name = "site"
	st.RenameSession(live, renamed)

	if key, ok := st.SessionKey(
		ShortcutIdentity{Origin: string(OriginLocal), Name: "site"},
	); !ok ||
		key != "w" {
		t.Fatalf("key after rename = %q, %v, want w", key, ok)
	}

	if _, ok := st.SessionKey(ShortcutIdentity{Origin: string(OriginLocal), Name: "blog"}); ok {
		t.Fatal("old name kept its key after rename")
	}

	st.DeleteSession(
		HistoryIdentity{Origin: string(OriginLocal), RepositorySource: "default", Name: "site"},
	)

	if key, ok := st.SessionKey(
		ShortcutIdentity{Origin: string(OriginLocal), Name: "site"},
	); !ok ||
		key != "w" {
		t.Fatalf("key after delete = %q, %v, want w kept for a session of the same name", key, ok)
	}

	if key, ok := st.SessionKey(
		ShortcutIdentity{Origin: string(OriginLocal), Name: "api"},
	); !ok ||
		key != "a" {
		t.Fatalf("unrelated key = %q, %v, want a", key, ok)
	}
}

func TestStateRenameOntoKeyedNameKeepsRenamedKey(t *testing.T) {
	st := &State{SessionKeys: []KeyAssignment{
		{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "blog"}, Key: "w"},
		{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "site"}, Key: "s"},
	}}

	st.RenameSession(
		HistoryIdentity{Origin: string(OriginLocal), Name: "blog"},
		HistoryIdentity{Origin: string(OriginLocal), Name: "site"},
	)

	want := []KeyAssignment{
		{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "site"}, Key: "w"},
	}
	if !slices.Equal(st.SessionKeys, want) {
		t.Fatalf("session keys = %#v, want %#v", st.SessionKeys, want)
	}
}

func TestValidateRejectsInvalidSessionKeys(t *testing.T) {
	tests := map[string][]KeyAssignment{
		"duplicate key": {
			{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "blog"}, Key: "w"},
			{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "api"}, Key: "w"},
		},
		"duplicate session": {
			{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "blog"}, Key: "w"},
			{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "blog"}, Key: "e"},
		},
		"upper case key": {
			{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "blog"}, Key: "W"},
		},
		"digit key": {
			{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "blog"}, Key: "1"},
		},
		"two letters": {
			{Session: ShortcutIdentity{Origin: string(OriginLocal), Name: "blog"}, Key: "we"},
		},
		"empty name": {{Session: ShortcutIdentity{Origin: string(OriginLocal)}, Key: "w"}},
	}

	for name, entries := range tests {
		t.Run(name, func(t *testing.T) {
			st := defaultState()
			st.SessionKeys = entries

			if err := st.Validate(); !errors.Is(err, strictjson.ErrInvalid) {
				t.Fatalf("Validate() error = %v, want invalid", err)
			}
		})
	}
}

func TestRenameSessionMergesStaleTargetHistoryKeepingNewest(t *testing.T) {
	oldIdent := HistoryIdentity{Origin: string(OriginLocal), Socket: "/tmp/s", Name: "blog"}
	targetIdent := HistoryIdentity{Origin: string(OriginLocal), Socket: "/tmp/s", Name: "api"}

	st := State{
		Version: CurrentHistoryVersion,
		SwitchHistory: []SwitchHistoryEntry{
			{Session: oldIdent, LastSwitchUnix: 100},
			{Session: targetIdent, LastSwitchUnix: 50},
		},
		RemoteSwitchHistory: []RemoteSwitchHistoryEntry{
			{Session: targetIdent, LastSwitchUnix: 80},
			{Session: oldIdent, LastSwitchUnix: 40},
		},
		AgentViewHistory: []AgentViewHistoryEntry{
			{Session: oldIdent, PaneID: "%1", ViewedAtUnixNano: 200},
			{Session: targetIdent, PaneID: "%1", ViewedAtUnixNano: 300},
		},
	}

	st.RenameSession(oldIdent, targetIdent)

	if err := st.Validate(); err != nil {
		t.Fatalf("Validate() after RenameSession error = %v", err)
	}

	if len(st.SwitchHistory) != 1 || st.SwitchHistory[0].LastSwitchUnix != 100 {
		t.Fatalf("SwitchHistory = %+v, want 1 entry with timestamp 100", st.SwitchHistory)
	}

	if len(st.RemoteSwitchHistory) != 1 || st.RemoteSwitchHistory[0].LastSwitchUnix != 80 {
		t.Fatalf(
			"RemoteSwitchHistory = %+v, want 1 entry with timestamp 80",
			st.RemoteSwitchHistory,
		)
	}

	if len(st.AgentViewHistory) != 1 || st.AgentViewHistory[0].ViewedAtUnixNano != 300 {
		t.Fatalf("AgentViewHistory = %+v, want 1 entry with timestamp 300", st.AgentViewHistory)
	}
}

func TestLoadStateWrongModeReportsUnsafeNotOversized(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "history.json")

	data := []byte(`{"version":3,"switchHistory":[],"remoteSwitchHistory":[],` +
		`"agentViewHistory":[],"lastAutosaveTimestamp":0,"popupDisplayMode":"",` +
		`"sessionKeys":[],"popupHeights":[]}`)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := NewHistoryStore(path).Load()
	if errors.Is(err, ErrHistoryOversized) {
		t.Fatalf("wrong file mode misclassified as ErrHistoryOversized: %v", err)
	}

	if !errors.Is(err, privatefs.ErrUnsafe) {
		t.Fatalf("HistoryStore.Load wrong file mode error = %v, want privatefs.ErrUnsafe", err)
	}
}
