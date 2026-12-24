package capture

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"
	"golang.org/x/sync/errgroup"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/config"
	"github.com/zigai/sesh/internal/integration/process"
	"github.com/zigai/sesh/internal/integration/tmuxserver"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/snapshot/model"
)

const (
	maxCaptureAttempts = 3
	captureRetryDelay  = 10 * time.Millisecond
	captureWorkerLimit = 6
)

var beforeCompareGraphHook func()

type Observation struct {
	Manifest             model.Manifest
	Artifacts            map[string][]byte
	FloatingPanesOmitted int
	skippedEnvironment   []string
}

type paneProcessRecord struct {
	pid        int
	birth      process.Identity
	foreground *process.Observation
	dead       bool
}

func (o *Observation) OmittedTerminalText() int {
	omitted := 0

	for _, pane := range o.Manifest.Panes {
		if pane.Terminal.Artifact == "" {
			omitted++
		}
	}

	return omitted
}

func Observe(
	ctx context.Context,
	server *gotmux.Server,
	selected []gotmux.SessionID,
) (Observation, error) {
	observation, err := observe(ctx, server, selected, nil, false, nil)
	return observation, captureError(err)
}

func ObserveWithProcessEnrichment(
	ctx context.Context,
	server *gotmux.Server,
	selected []gotmux.SessionID,
	envKeys []string,
) (Observation, error) {
	if err := process.ValidateEnvironmentKeys(envKeys); err != nil {
		return Observation{}, captureError(err)
	}

	observation, err := observe(ctx, server, selected, envKeys, true, nil)

	return observation, captureError(err)
}

func observe(
	ctx context.Context,
	server *gotmux.Server,
	selected []gotmux.SessionID,
	envKeys []string,
	enrichProcesses bool,
	agentSource agents.SessionSource,
) (Observation, error) {
	var lastErr error

	for attempt := range maxCaptureAttempts {
		if attempt > 0 {
			zerolog.Ctx(ctx).Debug().
				Str("component", "snapshot").
				Str("operation", "observe").
				Str("reason", "capture_changed").
				Int("attempt", attempt+1).
				Int("max_attempts", maxCaptureAttempts).
				Func(logging.Cause(lastErr)).
				Msg("tmux changed during capture; retrying")

			select {
			case <-ctx.Done():
				return Observation{}, captureError(ctx.Err())
			case <-time.After(captureRetryDelay):
			}
		}

		obs, err := observeOnce(ctx, server, selected, envKeys, enrichProcesses, agentSource)
		if err == nil {
			logSkippedEnvironment(ctx, obs.skippedEnvironment)

			return obs, nil
		}

		if !errors.Is(err, ErrChanged) {
			return Observation{}, err
		}

		lastErr = err
	}

	return Observation{}, lastErr
}

func observeOnce(
	ctx context.Context,
	server *gotmux.Server,
	selected []gotmux.SessionID,
	envKeys []string,
	enrichProcesses bool,
	agentSource agents.SessionSource,
) (Observation, error) {
	if len(selected) == 0 {
		return Observation{}, ErrSelection
	}

	if server == nil || server.Endpoint().SocketPath == "" {
		return Observation{}, tmuxserver.ErrEndpoint
	}

	started := time.Now().UnixNano()

	info, before, err := probeInitialSnapshot(ctx, server)
	if err != nil {
		return Observation{}, err
	}

	selected, skipUnsupported := resolveSelection(ctx, before, selected)

	m, floating, err := tiledGraphSelected(before, selected, skipUnsupported)
	if err != nil {
		return Observation{}, err
	}

	result := Observation{
		Manifest:             m,
		Artifacts:            make(map[string][]byte),
		FloatingPanesOmitted: floating,
		skippedEnvironment:   nil,
	}
	if err := result.collect(ctx, server, before); err != nil {
		return Observation{}, changedDuringCollectSelected(
			ctx,
			server,
			before,
			selected,
			skipUnsupported,
			err,
		)
	}

	var paneProcesses map[string]paneProcessRecord

	if enrichProcesses {
		records, err := result.processes(
			ctx,
			before,
			envKeys,
			agentSource,
			server.Endpoint().SocketPath,
		)
		if err != nil {
			return Observation{}, err
		}

		paneProcesses = records
	}

	if beforeCompareGraphHook != nil {
		beforeCompareGraphHook()
	}

	if err := compareGraphSelected(
		ctx,
		server,
		before,
		selected,
		skipUnsupported,
		&result.Manifest,
		paneProcesses,
	); err != nil {
		return Observation{}, err
	}

	if err := result.finalize(
		info,
		started,
		server.Endpoint().SocketPath,
		enrichProcesses,
	); err != nil {
		return Observation{}, err
	}

	return result, nil
}

func (o *Observation) finalize(
	info gotmux.ServerInfo,
	started int64,
	endpoint string,
	enriched bool,
) error {
	o.Manifest.Format, o.Manifest.Version = "sesh", model.Schema
	o.Manifest.StartedUnixNano, o.Manifest.FinishedUnixNano = started, time.Now().UnixNano()
	o.Manifest.Source.TmuxVersion = fmt.Sprint(info.Version)
	o.Manifest.Source.LibraryVersion, o.Manifest.Source.Consistency = tmuxserver.LibraryVersion, "observed"

	endpointScope, err := model.EndpointScope(endpoint)
	if err != nil {
		return oops.In("snapshot.capture").
			Code("capture_failed").
			With("operation", "scope_endpoint", "reason", "endpoint_not_canonical").
			Wrap(err)
	}

	o.Manifest.Source.EndpointScope = endpointScope
	o.Manifest.Evidence = observationEvidence(enriched, o.FloatingPanesOmitted > 0)
	o.Manifest = o.Manifest.CompactInheritedOptions()

	if err := o.Manifest.Validate(); err != nil {
		return oops.In("snapshot.capture").
			With("operation", "validate_observation").
			Wrapf(err, "validate observation")
	}

	return nil
}

func (o *Observation) processes(
	ctx context.Context,
	snapshot gotmux.Snapshot,
	envKeys []string,
	source agents.SessionSource,
	endpoint string,
) (map[string]paneProcessRecord, error) {
	liveAgents, err := recoveryAgents(ctx, source)
	if err != nil {
		return nil, err
	}

	filteredKeys := config.FilterProcessEnvironmentKeys(envKeys)
	records := make(map[string]paneProcessRecord, len(o.Manifest.Panes))

	panes := make(map[string]gotmux.PaneInfo, len(snapshot.Panes()))
	for _, info := range snapshot.Panes() {
		panes[ref("p", string(info.ID))] = info
	}

	paneInfos := make([]gotmux.PaneInfo, len(o.Manifest.Panes))
	for i := range o.Manifest.Panes {
		paneID := o.Manifest.Panes[i].ID

		paneInfo, found := panes[paneID]
		if !found {
			return nil, ErrChanged
		}

		paneInfos[i] = paneInfo
	}

	launches := make([]model.Launch, len(o.Manifest.Panes))
	results := make([]paneProcessRecord, len(o.Manifest.Panes))

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(captureWorkerLimit)

	for i := range o.Manifest.Panes {
		paneInfo := paneInfos[i]
		if paneInfo.Dead || paneInfo.PID <= 0 {
			o.Manifest.Panes[i].Dead = true
			launches[i] = model.Launch{
				Executable:  nil,
				Arguments:   nil,
				Directory:   nil,
				Environment: nil,
				Birth:       nil,
				Recovery:    model.RecoveryNonrestartable,
				Reason:      string(model.ReasonPaneDead),
			}
			results[i] = paneProcessRecord{
				pid:        paneInfo.PID,
				birth:      process.Identity{BootID: "", StartTime: 0},
				foreground: nil,
				dead:       true,
			}

			continue
		}

		resume := matchingAgentResume(liveAgents, endpoint, paneInfo)

		group.Go(func() error {
			launch, record, err := captureProcessLaunch(
				groupCtx,
				paneInfo.PID,
				filteredKeys,
				resume,
			)
			if err != nil {
				return err
			}

			launches[i], results[i] = launch, record

			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return nil, fmt.Errorf("observe pane processes: %w", err)
	}

	for i := range o.Manifest.Panes {
		o.Manifest.Panes[i].Launch = launches[i]
		records[o.Manifest.Panes[i].ID] = results[i]
	}

	return records, nil
}

func (o *Observation) collect(
	ctx context.Context,
	server *gotmux.Server,
	snapshot gotmux.Snapshot,
) error {
	if server.Transport() == gotmux.TransportSubprocess {
		return o.collectBatched(ctx, server, snapshot)
	}

	checks := []func() error{
		func() error { return o.globals(ctx, server) },
		func() error { return o.sessions(ctx, server, snapshot) },
		func() error { return o.windows(ctx, snapshot) },
		func() error { return o.panes(ctx, snapshot, server.Limits().OutputBytes) },
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}

	return nil
}

func (o *Observation) globals(ctx context.Context, server *gotmux.Server) error {
	for _, scoped := range []struct {
		name   string
		source optionLister
	}{
		{"server", server.Options()},
		{"global-session", server.GlobalSessionOptions()},
		{"global-window", server.GlobalWindowOptions()},
	} {
		values, err := options(ctx, scoped.name, scoped.source)
		if err != nil {
			return err
		}

		o.Manifest.Source.Options = append(o.Manifest.Source.Options, values...)
	}

	values, skipped, err := environment(ctx, server.Environment())
	if err != nil {
		return err
	}

	o.Manifest.Source.Environment = values
	o.skippedEnvironment = append(o.skippedEnvironment, skipped...)

	return nil
}

func (o *Observation) sessions(
	ctx context.Context,
	server *gotmux.Server,
	snapshot gotmux.Snapshot,
) error {
	lastAttached, err := sessionLastAttached(ctx, server)
	if err != nil {
		return err
	}

	type sessionResult struct {
		index       int
		settings    []model.Option
		environment []model.Variable
		skipped     []string
		lastAttach  int64
	}

	infos := snapshot.Sessions()
	results := make([]sessionResult, len(infos))
	matched := make([]bool, len(infos))

	for i, info := range infos {
		index := slices.IndexFunc(
			o.Manifest.Sessions,
			func(s model.Session) bool { return s.ID == ref("s", string(info.ID)) },
		)
		if index >= 0 {
			results[i].index = index
			results[i].lastAttach = lastAttached[info.ID]
			matched[i] = true
		}
	}

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(captureWorkerLimit)

	for i, info := range infos {
		if !matched[i] {
			continue
		}

		group.Go(func() error {
			settings, optErr := options(groupCtx, "session", info.Handle().Options())
			if optErr != nil {
				return optErr
			}

			values, skipped, envErr := environment(groupCtx, info.Handle().Environment())
			if envErr != nil {
				return envErr
			}

			results[i].settings = settings
			results[i].environment = values
			results[i].skipped = skipped

			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return fmt.Errorf("observe sessions: %w", err)
	}

	for i := range infos {
		if !matched[i] {
			continue
		}

		res := results[i]
		o.Manifest.Sessions[res.index].LastAttachedUnix = res.lastAttach
		o.Manifest.Sessions[res.index].Options = res.settings
		o.Manifest.Sessions[res.index].Environment = res.environment
		o.skippedEnvironment = append(o.skippedEnvironment, res.skipped...)
	}

	return nil
}

func sessionLastAttached(
	ctx context.Context,
	server *gotmux.Server,
) (map[gotmux.SessionID]int64, error) {
	sessions, err := server.SessionsWith(ctx, gotmux.QueryOptions{
		Filter:      "",
		ExtraFields: []string{"session_last_attached"},
	})
	if err != nil {
		return nil, oops.In("snapshot.capture").
			With("operation", "observe_session_last_attached").
			Wrapf(err, "observe session last attached")
	}

	result := make(map[gotmux.SessionID]int64, len(sessions))
	for _, info := range sessions {
		raw, ok := info.Raw("session_last_attached")
		if !ok {
			continue
		}

		value := strings.TrimSpace(string(raw))
		if value == "" {
			continue
		}

		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed < 0 {
			continue
		}

		result[info.ID] = parsed
	}

	return result, nil
}

func (o *Observation) windows(ctx context.Context, snapshot gotmux.Snapshot) error {
	infos := snapshot.Windows()
	indices := make([]int, len(infos))
	settingsList := make([][]model.Option, len(infos))

	for i, info := range infos {
		indices[i] = slices.IndexFunc(
			o.Manifest.Windows,
			func(w model.Window) bool { return w.ID == ref("w", string(info.ID)) },
		)
	}

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(captureWorkerLimit)

	for i, info := range infos {
		if indices[i] < 0 {
			continue
		}

		group.Go(func() error {
			settings, err := options(groupCtx, "window", info.Handle().Options())
			if err != nil {
				return err
			}

			settingsList[i] = settings

			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return fmt.Errorf("observe windows: %w", err)
	}

	for i, index := range indices {
		if index >= 0 {
			o.Manifest.Windows[index].Options = settingsList[i]
		}
	}

	return nil
}

func (o *Observation) panes(
	ctx context.Context,
	snapshot gotmux.Snapshot,
	outputLimit int64,
) error {
	type paneResult struct {
		index    int
		settings []model.Option
		data     []byte
		omitted  bool
	}

	infos := snapshot.Panes()
	results := make([]paneResult, len(infos))
	matched := make([]bool, len(infos))
	perPaneLimit := min(outputLimit, model.MaxArtifactBytes)

	for i, info := range infos {
		index := slices.IndexFunc(
			o.Manifest.Panes,
			func(p model.Pane) bool { return p.ID == ref("p", string(info.ID)) },
		)
		if index >= 0 {
			results[i].index = index
			matched[i] = true
		}
	}

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(captureWorkerLimit)

	for i, info := range infos {
		if !matched[i] {
			continue
		}

		group.Go(func() error {
			settings, optErr := options(groupCtx, "pane", info.Handle().Options())
			if optErr != nil {
				return optErr
			}

			data, omitted, capErr := captureWithinBudget(groupCtx, info.Handle(), perPaneLimit)
			if capErr != nil {
				return capErr
			}

			results[i].settings = settings
			results[i].data = data
			results[i].omitted = omitted

			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return fmt.Errorf("observe panes: %w", err)
	}

	var total int64

	for i, info := range infos {
		if !matched[i] {
			continue
		}

		res := results[i]
		o.Manifest.Panes[res.index].Options = res.settings

		if res.omitted || int64(len(res.data)) > model.MaxGenerationBytes-total {
			continue
		}

		total += int64(len(res.data))
		hash := sha256.Sum256(res.data)
		id := ref("a", string(info.ID))
		o.Artifacts[id] = res.data
		o.Manifest.Artifacts = append(
			o.Manifest.Artifacts,
			model.Artifact{
				ID:     id,
				Kind:   "terminal-text",
				Length: int64(len(res.data)),
				SHA256: hex.EncodeToString(hash[:]),
			},
		)
		o.Manifest.Panes[res.index].Terminal.Artifact = id
	}

	return nil
}

func (o *Observation) applyCapturedPanes(
	paneInfos []gotmux.PaneInfo,
	paneIndices []int,
	matchedPositions []int,
	paneOpts [][]model.Option,
	paneData [][]byte,
	paneOmitted []bool,
) {
	var total int64

	for k, pos := range matchedPositions {
		index := paneIndices[pos]
		o.Manifest.Panes[index].Options = paneOpts[pos]

		data := paneData[k]
		if paneOmitted[k] || int64(len(data)) > model.MaxGenerationBytes-total {
			continue
		}

		total += int64(len(data))
		hash := sha256.Sum256(data)
		id := ref("a", string(paneInfos[pos].ID))
		o.Artifacts[id] = data
		o.Manifest.Artifacts = append(
			o.Manifest.Artifacts,
			model.Artifact{
				ID:     id,
				Kind:   "terminal-text",
				Length: int64(len(data)),
				SHA256: hex.EncodeToString(hash[:]),
			},
		)
		o.Manifest.Panes[index].Terminal.Artifact = id
	}
}

func captureWithinBudget(
	ctx context.Context,
	pane gotmux.Pane,
	budget int64,
) ([]byte, bool, error) {
	if budget <= 0 {
		return nil, true, nil
	}

	var capture gotmux.CaptureOptions

	capture.EntireHistory, capture.IncludeEscapes, capture.PreserveSpaces = true, true, true
	capture.MaxBytes = budget

	data, err := pane.Capture(ctx, capture)
	if errors.Is(err, gotmux.ErrOutputLimit) {
		return nil, true, nil
	}

	if err != nil {
		return nil, false, oops.In("snapshot.capture").
			With("operation", "observe_terminal_text").
			Wrapf(err, "observe terminal text")
	}

	return data, false, nil
}

func compareGraph(
	ctx context.Context,
	server *gotmux.Server,
	before gotmux.Snapshot,
	selected []gotmux.SessionID,
	captured *model.Manifest,
	paneProcesses map[string]paneProcessRecord,
) error {
	return compareGraphSelected(ctx, server, before, selected, false, captured, paneProcesses)
}

func compareGraphSelected(
	ctx context.Context,
	server *gotmux.Server,
	before gotmux.Snapshot,
	selected []gotmux.SessionID,
	skipUnsupported bool,
	captured *model.Manifest,
	paneProcesses map[string]paneProcessRecord,
) error {
	after, err := reobserveGraph(ctx, server, before)
	if err != nil {
		return err
	}

	initial, _, err := tiledGraphSelected(before, selected, skipUnsupported)
	if err != nil {
		return err
	}

	baseline, err := stabilityBytes(initial)
	if err != nil {
		return err
	}

	projected, _, err := tiledGraphSelected(after, selected, skipUnsupported)
	if err != nil {
		return err
	}

	data, err := stabilityBytes(projected)
	if err != nil {
		return err
	}

	if !bytes.Equal(baseline, data) {
		return ErrChanged
	}

	if err := compareSelectedProcesses(before, after, projected); err != nil {
		return err
	}

	if err := revalidateProcesses(ctx, captured.Panes, paneProcesses); err != nil {
		return err
	}

	for index := range captured.Panes {
		captured.Panes[index].Title = projected.Panes[index].Title
	}

	return nil
}

func changedDuringCollect(
	ctx context.Context,
	server *gotmux.Server,
	before gotmux.Snapshot,
	selected []gotmux.SessionID,
	err error,
) error {
	return changedDuringCollectSelected(ctx, server, before, selected, false, err)
}

func changedDuringCollectSelected(
	ctx context.Context,
	server *gotmux.Server,
	before gotmux.Snapshot,
	selected []gotmux.SessionID,
	skipUnsupported bool,
	err error,
) error {
	if errors.Is(err, ErrChanged) || ctx.Err() != nil {
		return err
	}

	// A per-target query fails when its target goes away, such as a pane that exited, so a graph
	// that changed since it was observed makes the failure a state change.
	after, reobserveErr := reobserveGraph(ctx, server, before)
	if errors.Is(reobserveErr, ErrChanged) {
		return errors.Join(ErrChanged, err)
	}

	if reobserveErr != nil {
		return errors.Join(err, reobserveErr)
	}

	initial, _, initialErr := tiledGraphSelected(before, selected, skipUnsupported)
	if initialErr != nil {
		return errors.Join(err, initialErr)
	}

	projected, _, projectedErr := tiledGraphSelected(after, selected, skipUnsupported)
	if projectedErr != nil {
		return errors.Join(ErrChanged, err)
	}

	baseline, baselineErr := stabilityBytes(initial)
	current, currentErr := stabilityBytes(projected)

	if encodeErr := errors.Join(baselineErr, currentErr); encodeErr != nil {
		return errors.Join(err, encodeErr)
	}

	if !bytes.Equal(baseline, current) {
		return errors.Join(ErrChanged, err)
	}

	return err
}

func probeInitialSnapshot(
	ctx context.Context,
	server *gotmux.Server,
) (gotmux.ServerInfo, gotmux.Snapshot, error) {
	info, err := server.Probe(ctx)
	if err != nil {
		return gotmux.ServerInfo{}, gotmux.Snapshot{}, oops.In("snapshot.capture").
			With("operation", "probe_capture_source").
			Wrapf(err, "probe capture source")
	}

	before, err := server.Snapshot(ctx)
	if err != nil {
		return gotmux.ServerInfo{}, gotmux.Snapshot{}, oops.In("snapshot.capture").
			With("operation", "observe_source_graph").
			Wrapf(err, "observe source graph")
	}

	if !info.Identity.Equal(before.Identity) {
		return gotmux.ServerInfo{}, gotmux.Snapshot{}, ErrChanged
	}

	return info, before, nil
}

func revalidateProcesses(
	ctx context.Context,
	panes []model.Pane,
	paneProcesses map[string]paneProcessRecord,
) error {
	if paneProcesses == nil {
		return nil
	}

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(captureWorkerLimit)

	for _, pane := range panes {
		expected, exists := paneProcesses[pane.ID]
		if !exists {
			return ErrChanged
		}

		if expected.dead {
			continue
		}

		group.Go(func() error {
			return revalidatePaneProcess(groupCtx, expected)
		})
	}

	if err := group.Wait(); err != nil {
		return fmt.Errorf("revalidate pane processes: %w", err)
	}

	return nil
}

func revalidatePaneProcess(ctx context.Context, expected paneProcessRecord) error {
	postBirth, err := process.ReadIdentity(ctx, expected.pid)
	if err != nil {
		return errors.Join(ErrChanged, oops.In("snapshot.capture").
			With("operation", "revalidate_process").
			Wrapf(err, "revalidate process birth"))
	}

	if postBirth != expected.birth {
		return errors.Join(ErrChanged, oops.In("snapshot.capture").
			Code("process_identity_mismatch").
			With("operation", "revalidate_process").
			Wrapf(process.ErrIdentityMismatch, "process birth mismatch"))
	}

	if expected.foreground == nil {
		return nil
	}

	foreground, err := process.ObserveForeground(ctx, process.ForegroundRequest{
		PanePID:           expected.pid,
		ExpectedPaneBirth: expected.birth,
		EnvironmentKeys:   nil,
	})
	if err != nil {
		return errors.Join(ErrChanged, err)
	}

	if !sameProcessObservation(foreground, expected.foreground) {
		return ErrChanged
	}

	return nil
}

func reobserveGraph(
	ctx context.Context,
	server *gotmux.Server,
	before gotmux.Snapshot,
) (gotmux.Snapshot, error) {
	after, err := server.Snapshot(ctx)
	if err != nil {
		return gotmux.Snapshot{}, oops.In("snapshot.capture").
			With("operation", "reobserve_source_graph").
			Wrapf(err, "reobserve source graph")
	}

	if !before.Identity.Equal(after.Identity) {
		return gotmux.Snapshot{}, ErrChanged
	}

	afterProbe, err := server.Probe(ctx)
	if err != nil {
		return gotmux.Snapshot{}, oops.In("snapshot.capture").
			With("operation", "reprobe_capture_source").
			Wrapf(err, "reprobe capture source")
	}

	if !afterProbe.Identity.Equal(after.Identity) {
		return gotmux.Snapshot{}, ErrChanged
	}

	return after, nil
}

func stabilityBytes(m model.Manifest) ([]byte, error) {
	m.Panes = slices.Clone(m.Panes)
	for index := range m.Panes {
		m.Panes[index].Title = nil
		m.Panes[index].Terminal = model.Terminal{
			Artifact:  "",
			History:   0,
			Alternate: false,
			CursorX:   0,
			CursorY:   0,
			Mode:      nil,
		}
	}

	data, err := json.Marshal(m)
	if err != nil {
		return nil, oops.In("snapshot.capture").
			With("operation", "compare_graph").
			Wrapf(err, "encode graph observation")
	}

	return data, nil
}

func compareSelectedProcesses(
	before gotmux.Snapshot,
	after gotmux.Snapshot,
	projected model.Manifest,
) error {
	wanted := make(map[string]bool, len(projected.Panes))
	for _, pane := range projected.Panes {
		wanted[pane.ID] = true
	}

	for _, pane := range before.Panes() {
		if !wanted[ref("p", string(pane.ID))] {
			continue
		}

		next, found := after.Pane(pane.ID)
		if !found || next.PID != pane.PID || next.Dead != pane.Dead {
			return ErrChanged
		}
	}

	return nil
}

func observationEvidence(enriched bool, floatingOmitted bool) []model.Evidence {
	domains := []string{"S01", "S02", "S03", "S04", "S05", "S06", "S07", "S08", "S09", "S10"}

	result := make([]model.Evidence, 0, len(domains))
	for _, domain := range domains {
		evidence := model.Evidence{Domain: domain, Status: "observed", Reason: "observed_only"}
		switch domain {
		case "S03":
			if floatingOmitted {
				evidence.Reason = string(model.ReasonFloatingPanesOmitted)
			}
		case "S06":
			evidence.Reason = "terminal_checkpoint_unavailable"
		case "S07":
			if !enriched {
				evidence.Status, evidence.Reason = "unverified", "not_captured"
			}
		case "S08":
			evidence.Status, evidence.Reason = "unverified", "application_checkpoint_unavailable"
		}

		result = append(result, evidence)
	}

	return result
}
