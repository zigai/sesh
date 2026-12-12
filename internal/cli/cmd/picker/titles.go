//go:build linux || darwin

package picker

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/samber/oops"
	"github.com/zigai/aht/v2/pkg/aht"
	"github.com/zigai/aht/v2/pkg/registry"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/zigai/sesh/internal/agents"
	"github.com/zigai/sesh/internal/logging"
	"github.com/zigai/sesh/internal/session"
)

const (
	sessionTitlesFile = "sesh-session-titles.json"
	codexTitleTTL     = 15 * time.Second
)

type titleCache struct {
	restored bool
	//exhaustruct:optional
	mu    sync.Mutex
	cache map[string]titleState
	//exhaustruct:optional
	codexCache map[string]codexTitleEntry
	inflight   singleflight.Group
	//exhaustruct:optional
	episodeMu sync.Mutex
	//exhaustruct:optional
	readEpisode logging.Episode
	//exhaustruct:optional
	saveEpisode logging.Episode
}

type codexTitleEntry struct {
	title     string
	fetchedAt time.Time
}

type titleState struct {
	stamp sessionNameStamp
	title string
}

type storedSessionTitle struct {
	Title string           `json:"title"`
	Stamp sessionNameStamp `json:"stamp"`
}

func (c *titleCache) applyCached(
	observed []agents.AgentSession,
	summaries []session.AgentSummary,
) {
	lookups, registryIDs := titleLookups(observed)
	if len(lookups) == 0 {
		return
	}

	c.restore()

	titles := make([]string, len(lookups))

	c.mu.Lock()
	for i, lookup := range lookups {
		if lookup.Harness == aht.HarnessCodex {
			if entry, ok := c.codexCache[lookup.SessionID]; ok {
				titles[i] = entry.title
			}

			continue
		}

		if cached, ok := c.cache[titleCacheKey(lookup)]; ok {
			titles[i] = cached.title
		}
	}
	c.mu.Unlock()

	applyResolvedTitles(summaries, registryIDs, titles)
}

func (c *titleCache) refresh(ctx context.Context, observed []agents.AgentSession) bool {
	lookups, _ := titleLookups(observed)
	if len(lookups) == 0 {
		return false
	}

	c.restore()

	previousTitles := c.snapshotTitles(lookups)
	titles := make([]string, len(lookups))
	changed := make([]bool, len(lookups))
	failures := make([]error, len(lookups))
	codexIndexes, codexLookups := c.splitCodexLookups(lookups, titles, time.Now())

	var (
		readers  errgroup.Group
		codexErr error
	)

	readers.SetLimit(runtime.GOMAXPROCS(0))

	if len(codexLookups) > 0 {
		readers.Go(func() error {
			codexErr = c.fetchCodexTitles(ctx, codexLookups, codexIndexes, titles)

			return nil
		})
	}

	for i := range lookups {
		if lookups[i].Harness == aht.HarnessCodex {
			continue
		}

		readers.Go(func() error {
			titles[i], changed[i], failures[i] = c.title(ctx, lookups[i])

			return nil
		})
	}

	_ = readers.Wait()

	c.observeReads(ctx, errors.Join(codexErr, errors.Join(failures...)))

	if c.retain(lookups) || slices.Contains(changed, true) {
		c.persist(ctx)
	}

	afterTitles := c.snapshotTitles(lookups)
	for i, title := range afterTitles {
		if strings.TrimSpace(title) != strings.TrimSpace(previousTitles[i]) {
			return true
		}
	}

	return false
}

func (c *titleCache) snapshotTitles(lookups []aht.Session) []string {
	titles := make([]string, len(lookups))

	c.mu.Lock()
	defer c.mu.Unlock()

	for i, lookup := range lookups {
		if lookup.Harness == aht.HarnessCodex {
			if entry, ok := c.codexCache[lookup.SessionID]; ok {
				titles[i] = entry.title
			}

			continue
		}

		if cached, ok := c.cache[titleCacheKey(lookup)]; ok {
			titles[i] = cached.title
		}
	}

	return titles
}

func titleLookups(observed []agents.AgentSession) ([]aht.Session, []string) {
	lookups := make([]aht.Session, 0, len(observed))
	registryIDs := make([]string, 0, len(observed))

	for _, agent := range observed {
		lookup, ok := titleLookupSession(agent)
		if !ok {
			continue
		}

		lookups = append(lookups, lookup)
		registryIDs = append(registryIDs, agent.ID)
	}

	return lookups, registryIDs
}

func (c *titleCache) annotate(
	ctx context.Context,
	observed []agents.AgentSession,
	summaries []session.AgentSummary,
) {
	lookups, registryIDs := titleLookups(observed)
	if len(lookups) == 0 {
		return
	}

	c.restore()

	titles := make([]string, len(lookups))
	changed := make([]bool, len(lookups))
	failures := make([]error, len(lookups))
	codexIndexes, codexLookups := c.splitCodexLookups(lookups, titles, time.Now())

	var (
		readers  errgroup.Group
		codexErr error
	)

	readers.SetLimit(runtime.GOMAXPROCS(0))

	if len(codexLookups) > 0 {
		readers.Go(func() error {
			codexErr = c.fetchCodexTitles(ctx, codexLookups, codexIndexes, titles)

			return nil
		})
	}

	for i := range lookups {
		if lookups[i].Harness == aht.HarnessCodex {
			continue
		}

		readers.Go(func() error {
			titles[i], changed[i], failures[i] = c.title(ctx, lookups[i])

			return nil
		})
	}

	_ = readers.Wait()

	c.observeReads(ctx, errors.Join(codexErr, errors.Join(failures...)))

	if c.retain(lookups) || slices.Contains(changed, true) {
		c.persist(ctx)
	}

	applyResolvedTitles(summaries, registryIDs, titles)
}

func (c *titleCache) splitCodexLookups(
	lookups []aht.Session,
	titles []string,
	now time.Time,
) ([]int, []aht.Session) {
	var (
		indexes []int
		stale   []aht.Session
	)

	c.mu.Lock()
	defer c.mu.Unlock()

	for i, lookup := range lookups {
		if lookup.Harness != aht.HarnessCodex {
			continue
		}

		if entry, ok := c.codexCache[lookup.SessionID]; ok &&
			now.Sub(entry.fetchedAt) < codexTitleTTL {
			titles[i] = entry.title
		} else {
			indexes = append(indexes, i)
			stale = append(stale, lookup)
		}
	}

	return indexes, stale
}

func (c *titleCache) fetchCodexTitles(
	ctx context.Context,
	lookups []aht.Session,
	indexes []int,
	titles []string,
) error {
	found, err := aht.SessionTitles(ctx, lookups)
	for idx := range found {
		if idx < len(indexes) {
			titles[indexes[idx]] = found[idx]
		}
	}

	if err != nil {
		return oops.In("cli").With("operation", "read_session_titles").Wrap(err)
	}

	if len(found) != len(lookups) {
		return nil
	}

	fetchedAt := time.Now()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.codexCache == nil {
		c.codexCache = make(map[string]codexTitleEntry, len(lookups))
	}

	for idx, lookup := range lookups {
		c.codexCache[lookup.SessionID] = codexTitleEntry{
			title:     found[idx],
			fetchedAt: fetchedAt,
		}
	}

	return nil
}

func applyResolvedTitles(
	summaries []session.AgentSummary,
	registryIDs []string,
	titles []string,
) {
	byRegistryID := make(map[string]string, len(titles))

	for i, title := range titles {
		if title = strings.TrimSpace(title); title != "" {
			byRegistryID[registryIDs[i]] = title
		}
	}

	for i := range summaries {
		for j := range summaries[i].Agents {
			agent := &summaries[i].Agents[j]
			if title := byRegistryID[agent.RegistryID]; title != "" {
				agent.HarnessSession = title
				agent.Task = title
			}
		}
	}
}

func (c *titleCache) restore() {
	c.mu.Lock()
	if c.restored {
		c.mu.Unlock()

		return
	}

	c.restored = true
	c.mu.Unlock()

	loaded := loadSessionTitles(sessionTitlesPath())
	if len(loaded) == 0 {
		return
	}

	c.mu.Lock()
	if c.cache == nil {
		c.cache = loaded
	} else {
		for key, entry := range loaded {
			if _, exists := c.cache[key]; !exists {
				c.cache[key] = entry
			}
		}
	}
	c.mu.Unlock()
}

func (c *titleCache) persist(ctx context.Context) {
	path := sessionTitlesPath()
	if path == "" {
		return
	}

	c.mu.Lock()
	snapshot := make(map[string]titleState, len(c.cache))
	maps.Copy(snapshot, c.cache)
	c.mu.Unlock()

	err := saveSessionTitles(path, snapshot)

	c.episodeMu.Lock()
	changed := c.saveEpisode.Observe(err)
	c.episodeMu.Unlock()

	if !changed {
		return
	}

	if err != nil {
		zerolog.Ctx(ctx).Warn().Str("component", "picker").
			Str("operation", "save_session_titles").Str("status", "degraded").
			Str("reason", "save_failed").
			Func(logging.Cause(err)).Msg("session titles were not stored")

		return
	}

	zerolog.Ctx(ctx).Info().Str("component", "picker").
		Str("operation", "save_session_titles").Str("status", "recovered").
		Msg("session titles are stored again")
}

func (c *titleCache) observeReads(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}

	c.episodeMu.Lock()
	changed := c.readEpisode.Observe(err)
	c.episodeMu.Unlock()

	if !changed {
		return
	}

	if err == nil {
		zerolog.Ctx(ctx).Info().Str("component", "picker").
			Str("operation", "read_session_titles").Str("status", "recovered").
			Msg("session titles are read again")

		return
	}

	zerolog.Ctx(ctx).Warn().Str("component", "picker").
		Str("operation", "read_session_titles").Str("status", "degraded").
		Str("reason", "read_failed").
		Func(logging.Cause(err)).Msg("session titles were not read")
}

func (c *titleCache) title(ctx context.Context, lookup aht.Session) (string, bool, error) {
	// Codex titles come from the Codex index and SQLite state DB rather than the transcript file,
	// so transcript file stamps cannot detect renames.
	if lookup.Harness == aht.HarnessCodex {
		title, err := readSessionTitle(ctx, lookup)

		return title, false, err
	}

	info, statErr := os.Lstat(lookup.SessionPath)
	if statErr != nil || !info.Mode().IsRegular() {
		title, err := readSessionTitle(ctx, lookup)

		return title, false, err
	}

	stamp := newSessionNameStamp(info)
	key := titleCacheKey(lookup)

	c.mu.Lock()
	cached, ok := c.cache[key]
	c.mu.Unlock()

	if ok && cached.stamp == stamp {
		return cached.title, false, nil
	}

	updated := false

	value, err, _ := c.inflight.Do(key, func() (any, error) {
		title, err := readSessionTitle(ctx, lookup)
		if err != nil {
			return title, err
		}

		c.mu.Lock()
		if c.cache == nil {
			c.cache = make(map[string]titleState)
		}

		c.cache[key] = titleState{stamp: stamp, title: title}
		c.mu.Unlock()

		updated = true

		return title, nil
	})

	title, _ := value.(string)

	return title, updated, err
}

func readSessionTitle(ctx context.Context, lookup aht.Session) (string, error) {
	found, err := aht.SessionTitles(ctx, []aht.Session{lookup})
	if err != nil {
		return found[0], oops.In("cli").With("operation", "read_session_titles").Wrap(err)
	}

	return found[0], nil
}

func (c *titleCache) retain(lookups []aht.Session) bool {
	current := make(map[string]bool, len(lookups))
	for _, lookup := range lookups {
		current[titleCacheKey(lookup)] = true
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	removed := false

	for key := range c.cache {
		if !current[key] {
			delete(c.cache, key)

			removed = true
		}
	}

	return removed
}

func titleCacheKey(lookup aht.Session) string {
	return string(lookup.Harness) + "\x00" + lookup.SessionID + "\x00" + lookup.SessionPath
}

func sessionTitlesPath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		return ""
	}

	return filepath.Join(dir, sessionTitlesFile)
}

func loadSessionTitles(path string) map[string]titleState {
	if path == "" {
		return nil
	}

	encoded, err := os.ReadFile(path)
	if err != nil {
		return nil
	}

	var stored map[string]storedSessionTitle
	if json.Unmarshal(encoded, &stored) != nil {
		return nil
	}

	cache := make(map[string]titleState, len(stored))
	for key, entry := range stored {
		cache[key] = titleState{
			stamp: entry.Stamp,
			title: entry.Title,
		}
	}

	return cache
}

func saveSessionTitles(path string, cache map[string]titleState) error {
	if path == "" {
		return nil
	}

	stored := make(map[string]storedSessionTitle, len(cache))
	for key, entry := range cache {
		stored[key] = storedSessionTitle{
			Title: entry.title,
			Stamp: entry.stamp,
		}
	}

	encoded, err := json.Marshal(stored)
	if err != nil {
		return err
	}

	return writeAtomicTempFile(path, sessionTitlesFile+".*", encoded)
}

func titleLookupSession(agent agents.AgentSession) (aht.Session, bool) {
	var lookup aht.Session

	if agent.ID == "" || agent.HarnessSessionID == "" || agent.Harness == string(aht.HarnessPi) {
		return lookup, false
	}

	capabilities, ok := aht.Capabilities(aht.Harness(agent.Harness))
	if !ok || !capabilities.TitleLookup {
		return lookup, false
	}

	lookup.SchemaVersion = registry.StoreSchemaVersion
	lookup.Harness = aht.Harness(agent.Harness)
	lookup.SessionID = agent.HarnessSessionID
	lookup.SessionPath = agent.SessionPath

	return lookup, true
}
