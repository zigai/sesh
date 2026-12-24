//go:build linux || darwin

package session

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/snapshot/model"
	"github.com/zigai/sesh/internal/testsupport/snapfixture"
)

func TestPickAttachTargetPrecedence(t *testing.T) {
	live := []liveAttachSession{
		{id: "$1", name: "alpha", lastAttachedUnix: 0},
		{id: "$2", name: "beta", lastAttachedUnix: 0},
		{id: "$3", name: "main", lastAttachedUnix: 0},
	}

	t.Run("explicit match wins", func(t *testing.T) {
		got, err := pickAttachTarget("beta", live, nil, nil)
		if err != nil || got != "beta" {
			t.Fatalf("pickAttachTarget = (%q, %v), want (beta, nil)", got, err)
		}
	})

	t.Run("explicit missing fails", func(t *testing.T) {
		_, err := pickAttachTarget("missing", live, nil, nil)
		if !errors.Is(err, session.ErrSessionNotFound) {
			t.Fatalf("err = %v, want ErrSessionNotFound", err)
		}
	})

	t.Run("live last attached beats snapshot and history", func(t *testing.T) {
		liveWithTS := []liveAttachSession{
			{id: "$1", name: "alpha", lastAttachedUnix: 100},
			{id: "$2", name: "beta", lastAttachedUnix: 200},
		}
		snap := []model.Session{{Name: model.Bytes("alpha"), LastAttachedUnix: 900}}

		got, err := pickAttachTarget("", liveWithTS, snap, nil)
		if err != nil || got != "beta" {
			t.Fatalf("pickAttachTarget = (%q, %v), want (beta, nil)", got, err)
		}
	})

	t.Run("snapshot last attached beats history when server freshly restored", func(t *testing.T) {
		snap := []model.Session{
			{Name: model.Bytes("gone"), LastAttachedUnix: 999},
			{Name: model.Bytes("beta"), LastAttachedUnix: 500},
			{Name: model.Bytes("alpha"), LastAttachedUnix: 300},
		}
		hist := []session.SwitchHistoryEntry{
			{
				Session: session.HistoryIdentity{
					Origin: string(session.OriginLocal),
					Name:   "alpha",
				},
				LastSwitchUnix: 800,
			},
		}

		got, err := pickAttachTarget("", live, snap, hist)
		if err != nil || got != "beta" {
			t.Fatalf("pickAttachTarget = (%q, %v), want (beta, nil)", got, err)
		}
	})

	t.Run("history beats main when neither live nor snapshot has timestamps", func(t *testing.T) {
		hist := []session.SwitchHistoryEntry{
			{
				Session: session.HistoryIdentity{
					Origin: string(session.OriginSSH),
					Name:   "beta",
				},
				LastSwitchUnix: 900,
			},
			{
				Session: session.HistoryIdentity{
					Origin: string(session.OriginLocal),
					Name:   "alpha",
				},
				LastSwitchUnix: 400,
			},
		}

		got, err := pickAttachTarget("", live, nil, hist)
		if err != nil || got != "alpha" {
			t.Fatalf("pickAttachTarget = (%q, %v), want (alpha, nil)", got, err)
		}
	})

	t.Run("main beats first live session", func(t *testing.T) {
		got, err := pickAttachTarget("", live, nil, nil)
		if err != nil || got != "main" {
			t.Fatalf("pickAttachTarget = (%q, %v), want (main, nil)", got, err)
		}
	})

	t.Run("first live session is last fallback", func(t *testing.T) {
		got, err := pickAttachTarget("", live[:2], nil, nil)
		if err != nil || got != "alpha" {
			t.Fatalf("pickAttachTarget = (%q, %v), want (alpha, nil)", got, err)
		}
	})

	t.Run("empty live fails", func(t *testing.T) {
		_, err := pickAttachTarget("", nil, nil, nil)
		if !errors.Is(err, errNoLiveSessions) {
			t.Fatalf("err = %v, want errNoLiveSessions", err)
		}
	})
}

func TestListLiveAttachSessionsDistinguishesNoServerFromQueryError(t *testing.T) {
	t.Parallel()

	server, err := gotmux.New(gotmux.Config{SocketPath: filepath.Join(t.TempDir(), "missing.sock")})
	if err != nil {
		t.Fatal(err)
	}

	live, err := listLiveAttachSessions(t.Context(), server)
	if err != nil {
		t.Fatalf("missing tmux server returned error %v, want nil", err)
	}

	if len(live) != 0 {
		t.Fatalf("missing tmux server returned %+v, want empty", live)
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := listLiveAttachSessions(canceledCtx, server); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query error = %v, want context.Canceled", err)
	}
}

func TestLoadSnapshotSessionsReadsAnObservationOnlySaveWithoutWarning(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "snapshots")
	snapfixture.CommitOneSession(t, repoPath)

	var output bytes.Buffer

	ctx := zerolog.New(&output).WithContext(t.Context())
	reads := &attachReads{
		snapshot: logging.Episode{},
		history:  logging.Episode{},
		restore:  logging.Episode{},
	}

	sessions := reads.loadSnapshotSessions(ctx, repoPath)
	if len(sessions) != 1 || string(sessions[0].Name) != "work" {
		t.Fatalf("snapshot sessions = %+v, want the saved session %q", sessions, "work")
	}

	if output.Len() != 0 {
		t.Fatalf("reading the latest save logged: %s", output.String())
	}
}
