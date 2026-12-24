//go:build linux || darwin

package engine

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/integration/process"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/snapshot/store"
)

const restoreTargetBirthPrefix = "birth="

func ActiveRestores(ctx context.Context, repository *store.Repository) ([]OperationStatus, error) {
	if repository == nil {
		return nil, oops.In("snapshot").
			Code("repository_required").
			With("operation", "list_active_restores").
			Wrap(ErrRepositoryRequired)
	}

	catalog, err := repository.ReadCatalog(ctx)
	if err != nil {
		return nil, oops.In("snapshot").
			Code("inspect_failed").
			With("operation", "list_active_restores").
			Wrap(err)
	}

	var active []OperationStatus

	for _, op := range catalog.Operations {
		if op.State == "active" && validateRestoreOperation(op) == nil {
			active = append(active, operationStatus(op))
		}
	}

	return active, nil
}

func RestoreTargetedServer(
	ctx context.Context,
	repository *store.Repository,
	server *gotmux.Server,
) (bool, error) {
	if repository == nil {
		return false, oops.In("snapshot").
			Code("repository_required").
			With("operation", "find_server_restore").
			Wrap(ErrRepositoryRequired)
	}

	live, err := observeRestoreDaemonIdentity(ctx, server)
	if err != nil {
		return false, oops.In("snapshot").
			Code("daemon_identity_unavailable").
			With("operation", "find_server_restore").
			Wrap(err)
	}

	catalog, err := repository.ReadCatalog(ctx)
	if err != nil {
		return false, oops.In("snapshot").
			Code("inspect_failed").
			With("operation", "find_server_restore").
			Wrap(err)
	}

	instance := restoreTargetInstance(server.Endpoint().SocketPath, live.Server)

	for _, op := range catalog.Operations {
		if validateRestoreOperation(op) == nil && strings.HasPrefix(string(op.Target), instance) {
			return true, nil
		}
	}

	return false, nil
}

// SettleDeadRestores abandons, as bookkeeping only, every active restore whose daemon provably no
// longer runs and returns them. A restore whose daemon may run or cannot be checked stays active.
func SettleDeadRestores(
	ctx context.Context,
	repository *store.Repository,
) ([]OperationStatus, error) {
	active, err := ActiveRestores(ctx, repository)
	if err != nil {
		return nil, err
	}

	var settled []OperationStatus

	for _, op := range active {
		if !op.TargetDaemonGone(ctx) {
			continue
		}

		status, abandonErr := abandonRestore(ctx, repository, op.OperationID, "target_daemon_gone")
		if abandonErr != nil {
			return settled, abandonErr
		}

		settled = append(settled, status)
	}

	return settled, nil
}

func (s OperationStatus) TargetDaemonGone(ctx context.Context) bool {
	gone, err := restoreTargetDaemonGone(ctx, s.Target)
	if err != nil && ctx.Err() == nil {
		zerolog.Ctx(ctx).Warn().
			Str("component", "snapshot").
			Str("operation", "settle_dead_restores").
			Str("status", "degraded").
			Str("restore_id", s.OperationID).
			Func(logging.Cause(err)).
			Msg("restore target daemon identity unreadable; keeping the restore active")
	}

	return gone
}

func restoreTargetDaemonGone(ctx context.Context, target string) (bool, error) {
	pid, birth, ok := parseRestoreTargetDaemon(target)
	if !ok {
		return false, nil
	}

	recorded, err := process.ParseIdentity(birth)
	if err != nil {
		return false, oops.In("snapshot").
			With("operation", "parse_restore_target_birth").
			Wrapf(err, "parse restore target daemon birth")
	}

	current, err := process.ReadIdentity(ctx, pid)
	if errors.Is(err, process.ErrProcessVanished) || errors.Is(err, process.ErrProcessZombie) {
		return true, nil
	}

	if err != nil {
		return false, oops.In("snapshot").
			With("operation", "read_restore_target_daemon").
			Wrapf(err, "read restore target daemon identity")
	}

	return current != recorded, nil
}

func parseRestoreTargetDaemon(target string) (int, string, bool) {
	rest, ok := strings.CutPrefix(target, restoreTargetPrefix)
	if !ok {
		return 0, "", false
	}

	_, afterEndpoint, _ := strings.Cut(rest, "\n")
	pidLine, _, _ := strings.Cut(afterEndpoint, "\n")

	pid, err := strconv.Atoi(pidLine)
	if err != nil || pid <= 0 {
		return 0, "", false
	}

	for line := range strings.SplitSeq(rest, "\n") {
		if birth, found := strings.CutPrefix(line, restoreTargetBirthPrefix); found {
			return pid, birth, true
		}
	}

	return 0, "", false
}
