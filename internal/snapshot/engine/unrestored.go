//go:build linux || darwin

package engine

import (
	"context"
	"time"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/automation"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/snapshot/store"
)

type Unrestored struct {
	Sessions      []string
	ServerStarted time.Time
}

func UnrestoredSessions(
	ctx context.Context,
	server *gotmux.Server,
	repository *store.Repository,
) Unrestored {
	var none Unrestored

	if server == nil || repository == nil {
		return none
	}

	info, err := server.Probe(ctx)
	if err != nil {
		logRecoveryInspectionFailure(ctx, "find_unrestored", "probe", err)
		return none
	}

	_, manifest, err := repository.ReadPracticalCurrent(ctx)
	if err != nil {
		logRecoveryInspectionFailure(ctx, "find_unrestored", "current", err)
		return none
	}

	live, err := server.Sessions(ctx)
	if err != nil {
		logRecoveryInspectionFailure(ctx, "find_unrestored", "sessions", err)
		return none
	}

	saved := make([]string, 0, len(manifest.Sessions))
	for _, session := range manifest.Sessions {
		saved = append(saved, string(session.Name))
	}

	running := make([]string, 0, len(live))
	for _, session := range live {
		if tmuxserver.IsInternalSession(session.Name) {
			continue
		}

		running = append(running, session.Name)
	}

	started := info.Identity.Started

	return Unrestored{
		Sessions: automation.UnrestoredSessions(
			started,
			time.Unix(0, manifest.FinishedUnixNano),
			saved,
			running,
		),
		ServerStarted: started,
	}
}
