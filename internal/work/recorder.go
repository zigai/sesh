//go:build linux || darwin

package work

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/zigai/aht/v2/pkg/aht"
	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/task"
)

const maxIssueMessageBytes = 256

type transcriptStamp struct {
	size            int64
	modTimeUnixNano int64
}

type Recorder struct {
	store Store
	panes Panes

	server string

	//exhaustruct:optional
	mu                 sync.Mutex
	known              State
	taskByConversation map[string]string
	historyTried       map[string]transcriptStamp
	catalogEpisode     logging.Episode
}

type Panes func(context.Context) (task.PaneTasks, error)

func NewRecorder(store Store, panes Panes) *Recorder {
	return &Recorder{
		store:              store,
		panes:              panes,
		server:             "",
		known:              emptyState(),
		taskByConversation: map[string]string{},
		historyTried:       map[string]transcriptStamp{},
		catalogEpisode:     logging.Episode{},
	}
}

func (r *Recorder) Record(ctx context.Context, sessions []aht.Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	sightings, otherServer := r.sightingsForServer(sessions, r.server)
	if !otherServer && !r.known.changedBy(sightings, time.Now()) {
		return nil
	}

	panes, err := r.panes(ctx)
	if err != nil {
		return err
	}

	server := agents.NormalizeServerSocket(panes.Socket)
	if otherServer {
		sightings, _ = r.sightingsForServer(sessions, server)
		if !r.known.changedBy(sightings, time.Now()) {
			r.server = server

			return nil
		}
	}

	kept := sightings[:0]

	for _, seen := range sightings {
		if !agents.SameServerSocket(seen.Server, server) {
			continue
		}

		seen.Task = panes.TaskByPane[seen.Pane]
		kept = append(kept, seen)
	}

	titled := r.withHistory(ctx, kept, r.known)

	state, err := r.store.Update(ctx, func(state *State) error {
		state.Observe(
			titled,
			time.Now(),
			func(dir string) (string, string) { return branchOf(ctx, dir), projectOf(ctx, dir) },
		)

		return nil
	})
	if err != nil {
		return err
	}

	r.server = server
	for _, seen := range kept {
		r.taskByConversation[seen.Conversation] = seen.Task
	}

	r.known = state

	return nil
}

func (r *Recorder) sightingsForServer(sessions []aht.Session, server string) ([]Sighting, bool) {
	var (
		sightings   []Sighting
		otherServer bool
	)

	for _, agent := range agents.ObservedAgentSessions(sessions) {
		if server != "" && !agents.SameServerSocket(agent.ServerSocket, server) {
			otherServer = true

			continue
		}

		sightings = append(sightings, Sighting{
			Harness:      agent.Harness,
			Conversation: agent.HarnessSessionID,
			SessionPath:  agent.SessionPath,
			Resume:       agent.ResumeCommand,
			Title:        "",
			Directory:    agent.CWD,
			Project:      agent.ProjectRoot,
			Task:         r.taskByConversation[agent.HarnessSessionID],
			Server:       agent.ServerSocket,
			Pane:         agent.PaneID,
			PanePID:      agent.PanePID,
			TurnAt:       agent.ActivityChanged,
			PromptAt:     agent.PromptAt,
		})
	}

	return sightings, otherServer
}

func (r *Recorder) withHistory(ctx context.Context, sightings []Sighting, known State) []Sighting {
	complete := make(map[string]bool, len(known.Items))

	for _, item := range known.Items {
		if item.Title != "" && item.Project != "" {
			complete[item.Harness+"\x00"+item.Conversation] = true
		}
	}

	if r.historyTried == nil {
		r.historyTried = make(map[string]transcriptStamp)
	}

	var (
		attempted    bool
		firstHarness string
		firstKey     string
		firstErr     error
	)

	for index := range sightings {
		seen := &sightings[index]

		lookedUp, err := r.enrichSightingHistory(ctx, seen, complete)
		if !lookedUp {
			continue
		}

		attempted = true

		key := seen.Harness + "\x00" + seen.Conversation
		if err != nil && (firstErr == nil || key < firstKey) {
			firstErr = err
			firstHarness = seen.Harness
			firstKey = key
		}
	}

	if attempted {
		r.observeCatalog(ctx, firstHarness, firstErr)
	}

	return sightings
}

func (r *Recorder) enrichSightingHistory(
	ctx context.Context,
	seen *Sighting,
	complete map[string]bool,
) (bool, error) {
	key := seen.Harness + "\x00" + seen.Conversation
	if complete[key] || seen.SessionPath == "" {
		return false, nil
	}

	stamp, statErr := statTranscript(seen.SessionPath)
	if errors.Is(statErr, fs.ErrNotExist) {
		return false, nil
	}

	haveStamp := statErr == nil
	if haveStamp && r.historyTried[key] == stamp {
		return false, nil
	}

	conversation, ok, err := r.lookupTranscriptConversation(ctx, seen.Harness, seen.SessionPath)
	if err != nil {
		if !ok {
			if _, statErr := statTranscript(seen.SessionPath); errors.Is(statErr, fs.ErrNotExist) {
				return false, nil
			}
		}

		return true, err
	}

	if !ok {
		if haveStamp {
			r.historyTried[key] = stamp
		}

		return true, nil
	}

	seen.Title = conversationTitle(conversation)
	if seen.Project == "" {
		seen.Project = conversation.ProjectRoot
	}

	if haveStamp && (seen.Title == "" || seen.Project == "") {
		r.historyTried[key] = stamp
	}

	return true, nil
}

func (r *Recorder) lookupTranscriptConversation(
	ctx context.Context,
	harness string,
	sessionPath string,
) (history.Conversation, bool, error) {
	catalog := history.Catalog{
		Sources: []history.Source{
			{Harness: registry.Harness(harness), Path: sessionPath},
		},
		IndexPath: "",
		Progress:  nil,
	}

	var query history.ListQuery

	query.Limit = 1

	listed, err := catalog.List(ctx, query)

	return conversationFromListing(listed, err)
}

func conversationFromListing(listed history.Result, err error) (history.Conversation, bool, error) {
	if len(listed.Matches) > 0 && (err == nil || errors.Is(err, history.ErrIncomplete)) {
		return listed.Matches[0].Conversation, true, nil
	}

	if err != nil {
		return history.Conversation{}, false, catalogError(err, listed.Issues)
	}

	return history.Conversation{}, false, nil
}

func catalogError(err error, issues []history.Issue) error {
	builder := oops.In("work").
		Code("transcript_catalog_failed").
		With("operation", "read_transcript_catalog")

	if issue, ok := leadingIssue(issues); ok {
		builder = builder.With("path", issue.Path).
			With("reason", truncateIssueMessage(issue.Message))
	}

	return builder.Wrapf(err, "read transcript catalog")
}

func leadingIssue(issues []history.Issue) (history.Issue, bool) {
	for _, issue := range issues {
		if !issue.IsRecord {
			return issue, true
		}
	}

	if len(issues) > 0 {
		return issues[0], true
	}

	return history.Issue{}, false
}

func truncateIssueMessage(message string) string {
	if len(message) <= maxIssueMessageBytes {
		return message
	}

	return strings.ToValidUTF8(message[:maxIssueMessageBytes], "") + "…"
}

func (r *Recorder) observeCatalog(ctx context.Context, harness string, err error) {
	if ctx.Err() != nil || !r.catalogEpisode.Observe(err) {
		return
	}

	if err != nil {
		zerolog.Ctx(ctx).Warn().
			Str("component", "work").
			Str("operation", "read_transcript").
			Str("status", "degraded").
			Str("reason", "transcript_catalog_failed").
			Str("harness", harness).
			Func(logging.Cause(err)).
			Msg("agent transcript could not be read for a conversation title")

		return
	}

	zerolog.Ctx(ctx).Info().
		Str("component", "work").
		Str("operation", "read_transcript").
		Str("status", "recovered").
		Msg("agent transcript reads recovered")
}

func statTranscript(path string) (transcriptStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return transcriptStamp{}, fmt.Errorf("stat transcript: %w", err)
	}

	return transcriptStamp{size: info.Size(), modTimeUnixNano: info.ModTime().UnixNano()}, nil
}

func conversationTitle(conversation history.Conversation) string {
	const maxConversationTitleRunes = 200

	for _, title := range []string{
		conversation.CustomTitle,
		conversation.AITitle,
		conversation.Title,
		conversation.Prompt,
	} {
		if line, _, _ := strings.Cut(strings.TrimSpace(title), "\n"); line != "" {
			runes := []rune(line)
			if len(runes) > maxConversationTitleRunes {
				return string(runes[:maxConversationTitleRunes])
			}

			return line
		}
	}

	return ""
}
