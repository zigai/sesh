package capture

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"github.com/samber/oops"
	gotmux "github.com/zigai/gotmux/tmux"
	"golang.org/x/sync/errgroup"

	"github.com/zigai/sesh/internal/snapshot/model"
)

const (
	batchCommandByteLimit = 10 << 10
	batchMaxQueries       = 32
	batchMarkerPrefix     = "SESH-CAP-1:"
	batchCommandsPerQuery = 2
	batchSplitDivisor     = 2
	showEnvMaxArgs        = 4
	globalBatchQueries    = 5
	sessionBatchQueries   = 3
)

type batchQuery struct {
	command gotmux.Command
	apply   func([]byte) error
}

type batchedCollectPlan struct {
	globalServerOpts  []model.Option
	globalSessionOpts []model.Option
	globalWindowOpts  []model.Option
	globalEnvVisible  []gotmux.EnvironmentEntry
	globalEnvHidden   []gotmux.EnvironmentEntry

	sessionInfos   []gotmux.SessionInfo
	sessionIndices []int
	sessionOpts    [][]model.Option
	sessionEnvVis  [][]gotmux.EnvironmentEntry
	sessionEnvHid  [][]gotmux.EnvironmentEntry

	windowIndices []int
	windowOpts    [][]model.Option

	paneInfos            []gotmux.PaneInfo
	paneIndices          []int
	paneOpts             [][]model.Option
	matchedPanePositions []int
	matchedPaneHandles   []gotmux.Pane

	queries []batchQuery
}

func runBatchedQueries(
	ctx context.Context,
	server *gotmux.Server,
	queries []batchQuery,
) error {
	if len(queries) == 0 {
		return nil
	}

	marker := batchMarkerPrefix + rand.Text()

	markerCmd, err := gotmux.NewCommand("display-message", "-p", marker)
	if err != nil {
		return oops.In("snapshot.capture").
			With("operation", "prepare_batch_query").
			Wrapf(err, "build batch marker command")
	}

	chunks := chunkBatchQueries(queries, markerCmd)

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(captureWorkerLimit)

	for _, chunk := range chunks {
		group.Go(func() error {
			return runBatchChunk(groupCtx, server, chunk, markerCmd, marker)
		})
	}

	if err := group.Wait(); err != nil {
		return fmt.Errorf("observe batched settings: %w", err)
	}

	return nil
}

func chunkBatchQueries(queries []batchQuery, markerCmd gotmux.Command) [][]batchQuery {
	markerBytes := commandArgBytes(markerCmd) + len(" ; ")
	chunks := make([][]batchQuery, 0, (len(queries)+batchMaxQueries-1)/batchMaxQueries)

	start := 0
	size := 0

	for i, q := range queries {
		cost := commandArgBytes(q.command) + len(" ; ") + markerBytes
		if i > start && (i-start >= batchMaxQueries || size+cost > batchCommandByteLimit) {
			chunks = append(chunks, queries[start:i])
			start = i
			size = 0
		}

		size += cost
	}

	if start < len(queries) {
		chunks = append(chunks, queries[start:])
	}

	return chunks
}

func commandArgBytes(cmd gotmux.Command) int {
	size := len(cmd.Name()) + 1
	for _, arg := range cmd.Args() {
		size += len(arg) + 1
	}

	return size
}

func runBatchChunk(
	ctx context.Context,
	server *gotmux.Server,
	chunk []batchQuery,
	markerCmd gotmux.Command,
	marker string,
) error {
	cmds := make([]gotmux.Command, 0, len(chunk)*batchCommandsPerQuery)
	for _, q := range chunk {
		cmds = append(cmds, q.command, markerCmd)
	}

	seq, err := gotmux.Sequence(cmds...)
	if err != nil {
		return oops.In("snapshot.capture").
			With("operation", "prepare_batch_query").
			Wrapf(err, "build batch sequence")
	}

	res, err := server.RunSequence(ctx, seq)
	if err != nil {
		if errors.Is(err, gotmux.ErrOutputLimit) && len(chunk) > 1 {
			mid := len(chunk) / batchSplitDivisor

			leftErr := runBatchChunk(ctx, server, chunk[:mid], markerCmd, marker)
			if leftErr != nil {
				return leftErr
			}

			return runBatchChunk(ctx, server, chunk[mid:], markerCmd, marker)
		}

		return oops.In("snapshot.capture").
			With("operation", "observe_batched_settings").
			Wrapf(err, "observe batched settings")
	}

	delim := []byte(marker + "\n")
	parts := bytes.Split(res.Stdout, delim)

	if len(parts) != len(chunk)+1 || len(parts[len(chunk)]) != 0 {
		return oops.In("snapshot.capture").
			With("operation", "decode_batched_settings").
			Wrapf(gotmux.ErrProtocol, "unexpected batch framing")
	}

	for i, q := range chunk {
		if err := q.apply(parts[i]); err != nil {
			return err
		}
	}

	return nil
}

func showOptionsCommand(scope string, target string) (gotmux.Command, error) {
	var args []string

	switch scope {
	case "server":
		args = []string{"-s", "-A", "-H"}
	case "global-session":
		args = []string{"-g", "-A", "-H"}
	case "global-window":
		args = []string{"-g", "-w", "-A", "-H"}
	case "session":
		args = []string{"-t", target, "-H"}
	case "window":
		args = []string{"-w", "-t", target, "-H"}
	case "pane":
		args = []string{"-p", "-t", target, "-H"}
	default:
		return gotmux.Command{}, oops.In("snapshot.capture").
			With("operation", "observe_scoped_options", "scope", scope).
			Wrap(ErrUnsupported)
	}

	cmd, err := gotmux.NewCommand("show-options", args...)
	if err != nil {
		return gotmux.Command{}, oops.In("snapshot.capture").
			With("operation", "observe_scoped_options").
			Wrapf(err, "build show-options command")
	}

	return cmd, nil
}

func showEnvironmentCommand(target string, hidden bool) (gotmux.Command, error) {
	args := make([]string, 0, showEnvMaxArgs)
	if target == "" {
		args = append(args, "-g")
	} else {
		args = append(args, "-t", target)
	}

	if hidden {
		args = append(args, "-h")
	}

	args = append(args, "-s")

	cmd, err := gotmux.NewCommand("show-environment", args...)
	if err != nil {
		return gotmux.Command{}, oops.In("snapshot.capture").
			With("operation", "enumerate_environment").
			Wrapf(err, "build show-environment command")
	}

	return cmd, nil
}

func parseOptionEntries(data []byte) []gotmux.OptionEntry {
	var out []gotmux.OptionEntry

	for line := range bytes.SplitSeq(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}

		s := string(line)
		key, valueStr, hasVal := strings.Cut(s, " ")
		inherited := strings.HasSuffix(key, "*")
		name := strings.TrimSuffix(key, "*")

		var val gotmux.Value[string]
		if hasVal {
			val = gotmux.PresentValue(parseOptionValue(valueStr))
		} else {
			val = gotmux.UnavailableValue[string]()
		}

		out = append(out, gotmux.OptionEntry{
			Name:      name,
			Value:     val,
			Inherited: inherited,
		})
	}

	return out
}

func parseOptionValue(valueStr string) string {
	if seq, err := gotmux.ParseSequence("x " + valueStr); err == nil {
		if cmds := seq.Commands(); len(cmds) == 1 {
			if args := cmds[0].Args(); len(args) == 1 {
				return args[0]
			}
		}
	}

	return valueStr
}

func parseShellEnvironmentEntries(data []byte, hidden bool) ([]gotmux.EnvironmentEntry, error) {
	var out []gotmux.EnvironmentEntry

	rest := string(data)
	for rest != "" {
		if after, ok := strings.CutPrefix(rest, "unset "); ok {
			name, tail, found := strings.Cut(after, ";\n")
			if !found || !storedEnvName(name) {
				return nil, gotmux.ErrProtocol
			}

			out = append(out, gotmux.EnvironmentEntry{
				Name: name,
				Value: gotmux.EnvironmentValue{
					Value:  gotmux.UnavailableValue[string](),
					Unset:  true,
					Hidden: hidden,
				},
			})
			rest = tail

			continue
		}

		name, after, found := strings.Cut(rest, "=\"")
		if !found || !storedEnvName(name) {
			return nil, gotmux.ErrProtocol
		}

		value, tail, err := unescapeShellEnvValue(after)
		if err != nil {
			return nil, err
		}

		tail, found = strings.CutPrefix(tail, "; export "+name+";\n")
		if !found {
			return nil, gotmux.ErrProtocol
		}

		out = append(out, gotmux.EnvironmentEntry{
			Name: name,
			Value: gotmux.EnvironmentValue{
				Value:  gotmux.PresentValue(value),
				Unset:  false,
				Hidden: hidden,
			},
		})
		rest = tail
	}

	return out, nil
}

func unescapeShellEnvValue(s string) (string, string, error) {
	var b strings.Builder

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			return b.String(), s[i+1:], nil
		case '\\':
			i++
			if i == len(s) {
				return "", "", gotmux.ErrProtocol
			}
		}

		b.WriteByte(s[i])
	}

	return "", "", gotmux.ErrProtocol
}

func storedEnvName(name string) bool {
	if name == "" {
		return false
	}

	for _, c := range []byte(name) {
		if c <= ' ' || c == '=' || c == 0x7f {
			return false
		}
	}

	return true
}

func capturePanesBatched(
	ctx context.Context,
	server *gotmux.Server,
	handles []gotmux.Pane,
	perPaneLimit int64,
) ([][]byte, []bool, error) {
	data := make([][]byte, len(handles))
	omitted := make([]bool, len(handles))

	if len(handles) == 0 {
		return data, omitted, nil
	}

	if perPaneLimit <= 0 {
		for i := range omitted {
			omitted[i] = true
		}

		return data, omitted, nil
	}

	var capOpts gotmux.CaptureOptions

	capOpts.EntireHistory, capOpts.IncludeEscapes, capOpts.PreserveSpaces = true, true, true
	capOpts.MaxBytes = perPaneLimit

	if err := capturePaneRange(ctx, server, handles, capOpts, data, omitted); err != nil {
		return nil, nil, err
	}

	return data, omitted, nil
}

func capturePaneRange(
	ctx context.Context,
	server *gotmux.Server,
	handles []gotmux.Pane,
	opts gotmux.CaptureOptions,
	data [][]byte,
	omitted []bool,
) error {
	captures, err := server.CapturePanes(ctx, handles, opts)
	if err != nil {
		return handleCapturePaneError(ctx, server, handles, opts, data, omitted, err)
	}

	for i, entry := range captures {
		if errors.Is(entry.Err, gotmux.ErrOutputLimit) {
			omitted[i] = true

			continue
		}

		if entry.Err != nil {
			return oops.In("snapshot.capture").
				With("operation", "observe_terminal_text").
				Wrapf(entry.Err, "observe terminal text")
		}

		data[i] = entry.Output
	}

	return nil
}

func handleCapturePaneError(
	ctx context.Context,
	server *gotmux.Server,
	handles []gotmux.Pane,
	opts gotmux.CaptureOptions,
	data [][]byte,
	omitted []bool,
	err error,
) error {
	if !errors.Is(err, gotmux.ErrOutputLimit) {
		return oops.In("snapshot.capture").
			With("operation", "observe_terminal_text").
			Wrapf(err, "observe terminal text")
	}

	if len(handles) == 1 {
		omitted[0] = true

		return nil
	}

	mid := len(handles) / batchSplitDivisor
	if leftErr := capturePaneRange(
		ctx,
		server,
		handles[:mid],
		opts,
		data[:mid],
		omitted[:mid],
	); leftErr != nil {
		return leftErr
	}

	return capturePaneRange(ctx, server, handles[mid:], opts, data[mid:], omitted[mid:])
}

func (p *batchedCollectPlan) addOpt(scope string, target string, dst *[]model.Option) error {
	cmd, err := showOptionsCommand(scope, target)
	if err != nil {
		return err
	}

	p.queries = append(p.queries, batchQuery{
		command: cmd,
		apply: func(raw []byte) error {
			*dst = convertOptionEntries(scope, parseOptionEntries(raw))

			return nil
		},
	})

	return nil
}

func (p *batchedCollectPlan) addEnv(
	target string,
	hidden bool,
	dst *[]gotmux.EnvironmentEntry,
) error {
	cmd, err := showEnvironmentCommand(target, hidden)
	if err != nil {
		return err
	}

	p.queries = append(p.queries, batchQuery{
		command: cmd,
		apply: func(raw []byte) error {
			entries, err := parseShellEnvironmentEntries(raw, hidden)
			if err != nil {
				return oops.In("snapshot.capture").
					With("operation", "enumerate_environment").
					Wrapf(err, "enumerate environment")
			}

			*dst = entries

			return nil
		},
	})

	return nil
}

func (o *Observation) buildBatchedCollectPlan(
	snapshot gotmux.Snapshot,
) (*batchedCollectPlan, error) {
	sessionInfos := snapshot.Sessions()
	windowInfos := snapshot.Windows()
	paneInfos := snapshot.Panes()

	queryCap := globalBatchQueries + len(sessionInfos)*sessionBatchQueries +
		len(windowInfos) + len(paneInfos)

	plan := &batchedCollectPlan{
		globalServerOpts:     nil,
		globalSessionOpts:    nil,
		globalWindowOpts:     nil,
		globalEnvVisible:     nil,
		globalEnvHidden:      nil,
		sessionInfos:         sessionInfos,
		sessionIndices:       make([]int, len(sessionInfos)),
		sessionOpts:          make([][]model.Option, len(sessionInfos)),
		sessionEnvVis:        make([][]gotmux.EnvironmentEntry, len(sessionInfos)),
		sessionEnvHid:        make([][]gotmux.EnvironmentEntry, len(sessionInfos)),
		windowIndices:        make([]int, len(windowInfos)),
		windowOpts:           make([][]model.Option, len(windowInfos)),
		paneInfos:            paneInfos,
		paneIndices:          make([]int, len(paneInfos)),
		paneOpts:             make([][]model.Option, len(paneInfos)),
		matchedPanePositions: make([]int, 0, len(paneInfos)),
		matchedPaneHandles:   make([]gotmux.Pane, 0, len(paneInfos)),
		queries:              make([]batchQuery, 0, queryCap),
	}

	if err := errors.Join(
		plan.addOpt("server", "", &plan.globalServerOpts),
		plan.addOpt("global-session", "", &plan.globalSessionOpts),
		plan.addOpt("global-window", "", &plan.globalWindowOpts),
		plan.addEnv("", false, &plan.globalEnvVisible),
		plan.addEnv("", true, &plan.globalEnvHidden),
	); err != nil {
		return nil, err
	}

	for i, info := range sessionInfos {
		plan.sessionIndices[i] = indexOfSession(o.Manifest.Sessions, ref("s", string(info.ID)))
		if plan.sessionIndices[i] < 0 {
			continue
		}

		target := string(info.ID)
		if err := errors.Join(
			plan.addOpt("session", target, &plan.sessionOpts[i]),
			plan.addEnv(target, false, &plan.sessionEnvVis[i]),
			plan.addEnv(target, true, &plan.sessionEnvHid[i]),
		); err != nil {
			return nil, err
		}
	}

	for i, info := range windowInfos {
		plan.windowIndices[i] = indexOfWindow(o.Manifest.Windows, ref("w", string(info.ID)))
		if plan.windowIndices[i] < 0 {
			continue
		}

		if err := plan.addOpt("window", string(info.ID), &plan.windowOpts[i]); err != nil {
			return nil, err
		}
	}

	for i, info := range paneInfos {
		plan.paneIndices[i] = indexOfPane(o.Manifest.Panes, ref("p", string(info.ID)))
		if plan.paneIndices[i] < 0 {
			continue
		}

		plan.matchedPanePositions = append(plan.matchedPanePositions, i)
		plan.matchedPaneHandles = append(plan.matchedPaneHandles, info.Handle())

		if err := plan.addOpt("pane", string(info.ID), &plan.paneOpts[i]); err != nil {
			return nil, err
		}
	}

	return plan, nil
}

func (o *Observation) collectBatched(
	ctx context.Context,
	server *gotmux.Server,
	snapshot gotmux.Snapshot,
) error {
	plan, err := o.buildBatchedCollectPlan(snapshot)
	if err != nil {
		return err
	}

	var (
		lastAttached map[gotmux.SessionID]int64
		paneData     [][]byte
		paneOmitted  []bool
	)

	perPaneLimit := min(server.Limits().OutputBytes, model.MaxArtifactBytes)

	group, groupCtx := errgroup.WithContext(ctx)

	group.Go(func() error {
		var attachedErr error

		lastAttached, attachedErr = sessionLastAttached(groupCtx, server)

		return attachedErr
	})

	group.Go(func() error {
		return runBatchedQueries(groupCtx, server, plan.queries)
	})

	group.Go(func() error {
		var capErr error

		paneData, paneOmitted, capErr = capturePanesBatched(
			groupCtx,
			server,
			plan.matchedPaneHandles,
			perPaneLimit,
		)

		return capErr
	})

	if err := group.Wait(); err != nil {
		return fmt.Errorf("collect batched observation: %w", err)
	}

	return o.applyBatchedCollect(plan, lastAttached, paneData, paneOmitted)
}

func (o *Observation) applyBatchedCollect(
	plan *batchedCollectPlan,
	lastAttached map[gotmux.SessionID]int64,
	paneData [][]byte,
	paneOmitted []bool,
) error {
	o.Manifest.Source.Options = append(o.Manifest.Source.Options, plan.globalServerOpts...)
	o.Manifest.Source.Options = append(o.Manifest.Source.Options, plan.globalSessionOpts...)
	o.Manifest.Source.Options = append(o.Manifest.Source.Options, plan.globalWindowOpts...)

	globalEnv, globalSkipped, err := mergeEnvironmentEntries(
		plan.globalEnvVisible,
		plan.globalEnvHidden,
	)
	if err != nil {
		return err
	}

	o.Manifest.Source.Environment = globalEnv
	o.skippedEnvironment = append(o.skippedEnvironment, globalSkipped...)

	for i, info := range plan.sessionInfos {
		index := plan.sessionIndices[i]
		if index < 0 {
			continue
		}

		envVars, skipped, err := mergeEnvironmentEntries(
			plan.sessionEnvVis[i],
			plan.sessionEnvHid[i],
		)
		if err != nil {
			return err
		}

		o.Manifest.Sessions[index].LastAttachedUnix = lastAttached[info.ID]
		o.Manifest.Sessions[index].Options = plan.sessionOpts[i]
		o.Manifest.Sessions[index].Environment = envVars
		o.skippedEnvironment = append(o.skippedEnvironment, skipped...)
	}

	for i, index := range plan.windowIndices {
		if index >= 0 {
			o.Manifest.Windows[index].Options = plan.windowOpts[i]
		}
	}

	o.applyCapturedPanes(
		plan.paneInfos,
		plan.paneIndices,
		plan.matchedPanePositions,
		plan.paneOpts,
		paneData,
		paneOmitted,
	)

	return nil
}

func indexOfSession(sessions []model.Session, id string) int {
	for i := range sessions {
		if sessions[i].ID == id {
			return i
		}
	}

	return -1
}

func indexOfWindow(windows []model.Window, id string) int {
	for i := range windows {
		if windows[i].ID == id {
			return i
		}
	}

	return -1
}

func indexOfPane(panes []model.Pane, id string) int {
	for i := range panes {
		if panes[i].ID == id {
			return i
		}
	}

	return -1
}
