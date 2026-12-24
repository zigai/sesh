//go:build linux || darwin

package picker

import (
	"context"
	"sync"
	"time"

	gotmux "github.com/zigai/gotmux/tmux"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/session"
	"github.com/zigai/sesh/internal/task"
)

type initialReads struct {
	cancel     context.CancelFunc
	tmuxDone   chan struct{}
	agentsDone chan struct{}
	//exhaustruct:optional
	mu             sync.RWMutex
	tmuxResult     gotmux.ReadResult
	tmuxErr        error
	agentsObserved []agents.AgentSession
	agentsErr      error
	agentsDuration time.Duration
	agentsConsumed bool
	finished       bool
}

func startInitialReads(
	ctx context.Context,
	server *gotmux.Server,
	agentStore agents.SnapshotSource,
) *initialReads {
	var emptyRead gotmux.ReadResult

	readCtx, cancel := context.WithCancel(ctx)
	reads := &initialReads{
		cancel:         cancel,
		tmuxDone:       make(chan struct{}),
		agentsDone:     nil,
		tmuxResult:     emptyRead,
		tmuxErr:        nil,
		agentsObserved: nil,
		agentsErr:      nil,
		agentsDuration: 0,
		agentsConsumed: false,
		finished:       false,
	}

	go func() {
		defer close(reads.tmuxDone)

		reads.tmuxResult, reads.tmuxErr = server.Read(readCtx, gotmux.ReadRequest{
			Clients: gotmux.UnavailableValue[gotmux.QueryOptions](),
			Sessions: gotmux.PresentValue(gotmux.QueryOptions{
				ExtraFields: session.CatalogLiveExtraFields(),
				Filter:      "",
			}),
			Windows: gotmux.UnavailableValue[gotmux.QueryOptions](),
			Panes:   gotmux.UnavailableValue[gotmux.QueryOptions](),
			Records: []gotmux.RecordQuery{
				{
					Kind:   gotmux.ObjectKindPane,
					Fields: initialPaneFields(),
					Filter: "",
				},
			},
			ServerUserOptions:    nil,
			GlobalSessionOptions: nil,
		})
	}()

	if agentStore != nil {
		reads.agentsDone = make(chan struct{})

		go func() {
			defer close(reads.agentsDone)

			started := time.Now()
			reads.agentsObserved, reads.agentsErr = agents.LoadLiveAgents(readCtx, agentStore)
			reads.agentsDuration = time.Since(started)
		}()
	}

	return reads
}

func (r *initialReads) tmuxSnapshot(ctx context.Context) (gotmux.ReadResult, bool, error) {
	r.mu.RLock()
	finished := r.finished
	r.mu.RUnlock()

	if finished {
		return gotmux.ReadResult{}, false, nil
	}

	select {
	case <-r.tmuxDone:
	case <-ctx.Done():
		return gotmux.ReadResult{}, false, ctx.Err()
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	if r.finished {
		return gotmux.ReadResult{}, false, nil
	}

	return r.tmuxResult, true, r.tmuxErr
}

func (r *initialReads) takeAgents(
	ctx context.Context,
) ([]agents.AgentSession, time.Duration, bool, error) {
	if r.agentsDone == nil {
		return nil, 0, false, nil
	}

	r.mu.RLock()
	skip := r.finished || r.agentsConsumed
	r.mu.RUnlock()

	if skip {
		return nil, 0, false, nil
	}

	select {
	case <-r.agentsDone:
	case <-ctx.Done():
		return nil, 0, false, ctx.Err()
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.finished || r.agentsConsumed {
		return nil, 0, false, nil
	}

	r.agentsConsumed = true

	return r.agentsObserved, r.agentsDuration, true, r.agentsErr
}

func (r *initialReads) release() {
	r.mu.Lock()
	r.finished = true
	r.mu.Unlock()
}

func (r *initialReads) finish() {
	r.release()
	r.cancel()
	<-r.tmuxDone

	if r.agentsDone != nil {
		<-r.agentsDone
	}
}

func initialPaneFields() []string {
	paneFields := agents.PaneLocationFields()
	taskFields := task.PaneTaskFields()
	fields := make([]string, 0, len(paneFields)+len(taskFields))
	seen := make(map[string]bool, len(paneFields)+len(taskFields))

	for _, field := range paneFields {
		if !seen[field] {
			seen[field] = true
			fields = append(fields, field)
		}
	}

	for _, field := range taskFields {
		if !seen[field] {
			seen[field] = true
			fields = append(fields, field)
		}
	}

	return fields
}
