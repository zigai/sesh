//go:build linux || darwin

package remote

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/rs/zerolog"

	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/logging"
)

const (
	configWatchMinInterval    = 250 * time.Millisecond
	configWatchSafetyInterval = 30 * time.Second
)

var errNilConfigLoader = errors.New("remote config loader is not configured")

type configGeneration struct {
	content  []byte
	errClass string
}

type configFileStamp struct {
	exists          bool
	size            int64
	modTimeUnixNano int64
	mode            fs.FileMode
}

type configWatchRunner struct {
	path        string
	watchPath   string
	interval    time.Duration
	load        func([]byte) (config.RemoteConfig, error)
	reloads     chan ConfigReload
	state       configWatchState
	watcher     *fsnotify.Watcher
	watchedDirs map[string]bool
	eventsCh    <-chan fsnotify.Event
	errorsCh    <-chan error
	settleTimer *time.Timer
	settleCh    <-chan time.Time
	lastStamp   configFileStamp
	addEpisode  logging.Episode
	watchErrors logging.Episode
}

type configWatchState struct {
	previous    configGeneration
	hasPrevious bool
	pending     configGeneration
	hasPending  bool
	seenFile    bool
}

type ConfigReload struct {
	Remote config.RemoteConfig
	Err    error
}

func WatchRemoteConfig(
	ctx context.Context,
	path string,
	interval time.Duration,
	load func([]byte) (config.RemoteConfig, error),
) (<-chan ConfigReload, error) {
	if load == nil {
		return nil, errNilConfigLoader
	}

	reloads := make(chan ConfigReload, 1)

	go runConfigWatch(ctx, path, max(interval, configWatchMinInterval), load, reloads)

	return reloads, nil
}

func runConfigWatch(
	ctx context.Context,
	path string,
	interval time.Duration,
	load func([]byte) (config.RemoteConfig, error),
	reloads chan ConfigReload,
) {
	defer close(reloads)

	runner := openConfigWatchRunner(ctx, path, interval, load, reloads)
	defer runner.close()

	runner.deliver(ctx)

	pollTicker := time.NewTicker(runner.pollInterval())
	defer pollTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-runner.eventsCh:
			if !ok {
				logConfigWatchDegraded(ctx, "watcher_closed", nil,
					"remote config watcher closed; polling for changes")
				runner.disableWatcher()
				pollTicker.Reset(interval)

				continue
			}

			if runner.watchErrors.Observe(nil) {
				logConfigWatchRecovered(ctx, "watcher_events")
			}

			runner.armSettle()
		case watchErr, ok := <-runner.errorsCh:
			if !ok {
				runner.errorsCh = nil

				continue
			}

			if runner.watchErrors.Observe(watchErr) {
				logConfigWatchDegraded(ctx, "watcher_error", watchErr,
					"remote config watcher reported an error")
			}

			runner.armSettle()
		case <-runner.settleCh:
			runner.settleCh = nil
			runner.deliver(ctx)
		case <-pollTicker.C:
			runner.onPollTick(ctx, pollTicker)
		}
	}
}

func openConfigWatchRunner(
	ctx context.Context,
	path string,
	interval time.Duration,
	load func([]byte) (config.RemoteConfig, error),
	reloads chan ConfigReload,
) *configWatchRunner {
	watchPath := resolveWatchPath(path)
	runner := &configWatchRunner{
		path:      path,
		watchPath: watchPath,
		interval:  interval,
		load:      load,
		reloads:   reloads,
		state: configWatchState{
			previous:    configGeneration{content: nil, errClass: ""},
			hasPrevious: false,
			pending: configGeneration{
				content:  nil,
				errClass: "",
			},
			hasPending: false,
			seenFile:   false,
		},
		watcher:     nil,
		watchedDirs: make(map[string]bool),
		eventsCh:    nil,
		errorsCh:    nil,
		settleTimer: nil,
		settleCh:    nil,
		lastStamp:   statConfigPath(watchPath),
		addEpisode:  logging.Episode{},
		watchErrors: logging.Episode{},
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		logConfigWatchDegraded(ctx, "watcher_unavailable", err,
			"remote config watcher unavailable; polling for changes")

		return runner
	}

	runner.watcher = watcher
	runner.syncWatchedDirs(ctx)

	return runner
}

func (r *configWatchRunner) close() {
	if r.settleTimer != nil {
		r.settleTimer.Stop()
	}

	if r.watcher != nil {
		_ = r.watcher.Close()
	}
}

func (r *configWatchRunner) disableWatcher() {
	if r.watcher != nil {
		_ = r.watcher.Close()
		r.watcher = nil
	}

	r.eventsCh = nil
	r.errorsCh = nil
	r.watchedDirs = make(map[string]bool)
}

func (r *configWatchRunner) pollInterval() time.Duration {
	if len(r.watchedDirs) > 0 {
		return configWatchSafetyInterval
	}

	return r.interval
}

func (r *configWatchRunner) syncWatchedDirs(ctx context.Context) bool {
	if r.watcher == nil {
		return false
	}

	added := false

	var (
		addErr     error
		failedDirs []string
	)

	for _, dir := range watchDirectoriesForPath(r.watchPath) {
		if r.watchedDirs[dir] {
			continue
		}

		if err := r.watcher.Add(dir); err != nil {
			addErr = errors.Join(addErr, err)

			failedDirs = append(failedDirs, dir)

			continue
		}

		r.watchedDirs[dir] = true
		r.eventsCh = r.watcher.Events
		r.errorsCh = r.watcher.Errors
		added = true
	}

	if r.addEpisode.Observe(addErr) {
		logWatchDirectories(ctx, addErr, failedDirs)
	}

	return added
}

func (r *configWatchRunner) armSettle() {
	if r.settleTimer != nil {
		if !r.settleTimer.Stop() {
			select {
			case <-r.settleTimer.C:
			default:
			}
		}

		r.settleTimer.Reset(r.interval)
	} else {
		r.settleTimer = time.NewTimer(r.interval)
	}

	r.settleCh = r.settleTimer.C
}

func (r *configWatchRunner) deliver(ctx context.Context) {
	r.syncWatchedDirs(ctx)
	r.lastStamp = statConfigPath(r.watchPath)

	content, err := config.ReadSourceFile(r.path)

	reload, changed := r.state.next(content, err, r.load)
	if changed {
		enqueueReload(ctx, r.reloads, reload)
	}

	if r.state.hasPending {
		r.armSettle()
	}
}

func (r *configWatchRunner) onPollTick(ctx context.Context, pollTicker *time.Ticker) {
	wasWatching := len(r.watchedDirs) > 0
	if r.syncWatchedDirs(ctx) && !wasWatching {
		pollTicker.Reset(configWatchSafetyInterval)
		r.deliver(ctx)

		return
	}

	if current := statConfigPath(r.watchPath); current != r.lastStamp || r.state.hasPending {
		r.deliver(ctx)
	}
}

func logConfigWatchDegraded(ctx context.Context, reason string, err error, message string) {
	zerolog.Ctx(ctx).Warn().
		Str("component", "remote_monitor").
		Str("operation", "watch_config").
		Str("status", "degraded").
		Str("reason", reason).
		Func(logging.Cause(err)).
		Msg(message)
}

func logConfigWatchRecovered(ctx context.Context, reason string) {
	zerolog.Ctx(ctx).Info().
		Str("component", "remote_monitor").
		Str("operation", "watch_config").
		Str("status", "recovered").
		Str("reason", reason).
		Msg("remote config watcher recovered")
}

func logWatchDirectories(ctx context.Context, addErr error, failedDirs []string) {
	if addErr == nil {
		logConfigWatchRecovered(ctx, "watch_directories_added")

		return
	}

	zerolog.Ctx(ctx).Warn().
		Str("component", "remote_monitor").
		Str("operation", "watch_config").
		Str("status", "degraded").
		Str("reason", "watch_directory_failed").
		Strs("directories", failedDirs).
		Func(logging.Cause(addErr)).
		Msg("remote config watcher cannot watch directories; polling for changes")
}

func resolveWatchPath(path string) string {
	if path != "" {
		return path
	}

	if envPath := os.Getenv("SESH_CONFIG"); envPath != "" {
		return envPath
	}

	return config.DefaultConfigPath()
}

func watchDirectoriesForPath(path string) []string {
	if path == "" {
		return nil
	}

	dir := filepath.Dir(path)
	dirs := []string{dir}

	if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		parent := filepath.Dir(dir)
		if parent != dir {
			dirs = append(dirs, parent)
		}
	}

	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != "" {
		targetDir := filepath.Dir(resolved)
		if !slices.Contains(dirs, targetDir) {
			dirs = append(dirs, targetDir)
		}
	}

	return dirs
}

func statConfigPath(path string) configFileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return configFileStamp{exists: false, size: 0, modTimeUnixNano: 0, mode: 0}
	}

	return configFileStamp{
		exists:          true,
		size:            info.Size(),
		modTimeUnixNano: info.ModTime().UnixNano(),
		mode:            info.Mode(),
	}
}

func (state *configWatchState) next(
	content []byte,
	readErr error,
	load func([]byte) (config.RemoteConfig, error),
) (ConfigReload, bool) {
	var noReload ConfigReload

	if readErr != nil {
		state.hasPending = false

		generation := configGeneration{content: nil, errClass: configWatchErrorClass(readErr)}
		if state.hasPrevious && generation.equal(state.previous) {
			return noReload, false
		}

		state.previous = generation
		state.hasPrevious = true

		if !state.seenFile && errors.Is(readErr, fs.ErrNotExist) {
			return noReload, false
		}

		var emptyRemote config.RemoteConfig

		return ConfigReload{Remote: emptyRemote, Err: readErr}, true
	}

	generation := configGeneration{content: content, errClass: ""}
	if state.hasPrevious && generation.equal(state.previous) {
		return noReload, false
	}

	if !state.hasPending || !generation.equal(state.pending) {
		state.pending = generation
		state.hasPending = true

		return noReload, false
	}

	state.previous = generation
	state.hasPrevious = true
	state.hasPending = false
	state.seenFile = true

	remoteConfig, loadErr := load(content)

	return ConfigReload{Remote: remoteConfig, Err: loadErr}, true
}

func (generation configGeneration) equal(other configGeneration) bool {
	return generation.errClass == other.errClass && bytes.Equal(generation.content, other.content)
}

func configWatchErrorClass(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "not_found"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	default:
		return "unreadable"
	}
}

func enqueueReload(ctx context.Context, reloads chan ConfigReload, reload ConfigReload) {
	select {
	case reloads <- reload:
		return
	default:
	}

	select {
	case <-reloads:
	default:
	}

	select {
	case reloads <- reload:
	case <-ctx.Done():
	}
}
