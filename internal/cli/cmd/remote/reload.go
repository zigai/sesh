//go:build linux || darwin

package remote

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/zigai/sesh/internal/cli/clibase"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/remote"
)

const configReloadInterval = 250 * time.Millisecond

type monitorReloads struct {
	configs <-chan config.RemoteConfig
	cancel  context.CancelFunc
	done    <-chan struct{}
	//exhaustruct:optional
	once sync.Once
}

func startRemoteMonitorReloads(ctx context.Context, cmd *cobra.Command) (*monitorReloads, error) {
	path, load, enabled, err := monitorReloadSource(ctx, cmd)
	if err != nil {
		return nil, err
	}

	reloads := &monitorReloads{configs: nil, cancel: nil, done: nil}
	if !enabled {
		return reloads, nil
	}

	watchContext, cancel := context.WithCancel(ctx)

	observed, err := remote.WatchRemoteConfig(watchContext, path, configReloadInterval, load)
	if err != nil {
		cancel()

		return nil, cliError("watch_remote_config", err)
	}

	configs := make(chan config.RemoteConfig, 1)
	done := make(chan struct{})

	reloads.configs = configs
	reloads.cancel = cancel
	reloads.done = done

	go bridgeRemoteMonitorReloads(watchContext, observed, configs, done)

	return reloads, nil
}

func monitorReloadSource(
	ctx context.Context,
	cmd *cobra.Command,
) (string, func([]byte) (config.RemoteConfig, error), bool, error) {
	noConfig, err := cmd.Flags().GetBool("no-config")
	if err != nil {
		return "", nil, false, cliError("read_no_config_flag", err)
	}

	configuredPath, err := cmd.Flags().GetString("config")
	if err != nil {
		return "", nil, false, cliError("read_config_flag", err)
	}

	if noConfig || configuredPath == "-" {
		return "", nil, false, nil
	}

	load := func(content []byte) (config.RemoteConfig, error) {
		return loadRemoteConfigBytes(ctx, content)
	}

	if configuredPath == "" {
		return "", load, true, nil
	}

	path, err := filepath.Abs(filepath.Clean(configuredPath))
	if err != nil {
		return "", nil, false, cliError("resolve_remote_config_path", err)
	}

	return path, load, true, nil
}

func loadRemoteConfigBytes(ctx context.Context, content []byte) (config.RemoteConfig, error) {
	cfg, err := config.Load(
		config.WithExplicitPath("-"),
		config.WithInput(bytes.NewReader(content)),
	)
	if err != nil {
		return config.RemoteConfig{}, cliError("reload_remote_config", err)
	}

	if err := clibase.SetLogLevel(ctx, cfg.Settings.LogLevel); err != nil {
		zerolog.Ctx(ctx).Warn().
			Str("component", "remote_monitor").
			Str("operation", "reload_config").
			Str("status", "degraded").
			Str("reason", "log_level_update_failed").
			Func(logging.Cause(err)).
			Msg("remote monitor log level update failed")
	}

	return cfg.Remote, nil
}

func bridgeRemoteMonitorReloads(
	ctx context.Context,
	observed <-chan remote.ConfigReload,
	configs chan config.RemoteConfig,
	done chan struct{},
) {
	defer close(done)
	defer close(configs)

	var episode logging.Episode

	for reload := range observed {
		changed := episode.Observe(reload.Err)
		if reload.Err != nil {
			if changed {
				zerolog.Ctx(ctx).Warn().
					Str("component", "remote_monitor").
					Str("operation", "reload_config").
					Str("status", "degraded").
					Str("reason", "invalid_configuration").
					Func(logging.Cause(reload.Err)).
					Msg("remote monitor configuration reload rejected")
			}

			continue
		}

		if changed {
			zerolog.Ctx(ctx).
				Info().
				Str("component", "remote_monitor").
				Str("operation", "reload_config").
				Str("status", "recovered").
				Str("reason", "configuration_valid").
				Msg("remote monitor configuration reload recovered")
		}

		enqueueRemoteConfig(ctx, configs, reload.Remote)
	}
}

func enqueueRemoteConfig(
	ctx context.Context,
	configs chan config.RemoteConfig,
	remoteConfig config.RemoteConfig,
) {
	select {
	case configs <- remoteConfig:
		return
	default:
	}

	select {
	case <-configs:
	default:
	}

	select {
	case configs <- remoteConfig:
	case <-ctx.Done():
	}
}

func (reloads *monitorReloads) close() {
	if reloads == nil {
		return
	}

	reloads.once.Do(func() {
		if reloads.cancel != nil {
			reloads.cancel()
		}

		if reloads.done != nil {
			<-reloads.done
		}
	})
}
