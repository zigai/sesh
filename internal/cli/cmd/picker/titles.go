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
	dynamicTitleTTL   = 15 * time.Second
)

type titleCache struct {
	restored bool
	//exhaustruct:optional
	cacheMu    sync.Mutex
	cache map[string]titleState
	//exhaustruct:optional
	ttlCache map[string]ttlTitleEntry
	inflight singleflight.Group
	//exhaustruct:optional
	episodeMu sync.Mutex
	//exhaustruct:optional
	readEpisode logging.Episode
	//exhaustruct:optional
	saveEpisode logging.Episode
}

type ttlTitleEntry struct {
	title     string
	fetchedAt time.Time
}

type ttlTitleBatch struct {
	indexes []int
	lookups []aht.Session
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
	applyResolvedTitles(summaries, registryIDs, c.snapshotTitles(lookups))
}

func (c *titleCache) refresh(ctx context.Context, observed []agents.AgentSession) bool {
	lookups, _ := titleLookups(observed)
	if len(lookups) == 0 {
		return false
	}

	c.restore()

	previousTitles := c.snapshotTitles(lookups)
	c.loadTitles(ctx, lookups)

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

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	for i, lookup := range lookups {
		if usesTTLTitleCache(lookup) {
			if entry, ok := c.ttlCache[ttlTitleKey(lookup)]; ok {
				titles[i] = entry.title
			}

			continue
		}

		if cached, ok := c.cache[titleCacheKey(lookup)]; ok {
			titles[i] = cached.title

			continue
		}

		if entry, ok := c.ttlCache[ttlTitleKey(lookup)]; ok {
			titles[i] = entry.title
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
	applyResolvedTitles(summaries, registryIDs, c.loadTitles(ctx, lookups))
}

func (c *titleCache) loadTitles(ctx context.Context, lookups []aht.Session) []string {
	titles := make([]string, len(lookups))
	changed := make([]bool, len(lookups))
	failures := make([]error, len(lookups))
	ttlBatches := c.splitTTLLookups(lookups, titles, time.Now())
	ttlFailures := make([]error, len(ttlBatches))

	var readers errgroup.Group

	readers.SetLimit(runtime.GOMAXPROCS(0))

	for batchIndex, batch := range ttlBatches {
		readers.Go(func() error {
			ttlFailures[batchIndex] = c.fetchTTLTitles(ctx, batch, titles)

			return nil
		})
	}

	for i := range lookups {
		if usesTTLTitleCache(lookups[i]) {
			continue
		}

		readers.Go(func() error {
			titles[i], changed[i], failures[i] = c.title(ctx, lookups[i])

			return nil
		})
	}

	_ = readers.Wait()

	c.observeReads(ctx, errors.Join(errors.Join(ttlFailures...), errors.Join(failures...)))

	if c.retain(lookups) || slices.Contains(changed, true) {
		c.persist(ctx)
	}

	return titles
}

func (c *titleCache) splitTTLLookups(
	lookups []aht.Session,
	titles []string,
	now time.Time,
) []ttlTitleBatch {
	var (
		batches   []ttlTitleBatch
		byHarness map[aht.Harness]int
	)

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	for i, lookup := range lookups {
		if !usesTTLTitleCache(lookup) {
			continue
		}

		if entry, ok := c.ttlCache[ttlTitleKey(lookup)]; ok &&
			now.Sub(entry.fetchedAt) < dynamicTitleTTL {
			titles[i] = entry.title

			continue
		}

		if byHarness == nil {
			byHarness = make(map[aht.Harness]int)
		}

		pos, exists := byHarness[lookup.Harness]
		if !exists {
			pos = len(batches)
			byHarness[lookup.Harness] = pos

			batches = append(batches, ttlTitleBatch{indexes: nil, lookups: nil})
		}

		batches[pos].indexes = append(batches[pos].indexes, i)
		batches[pos].lookups = append(batches[pos].lookups, lookup)
	}

	return batches
}

func (c *titleCache) fetchTTLTitles(
	ctx context.Context,
	batch ttlTitleBatch,
	titles []string,
) error {
	found, err := aht.SessionTitles(ctx, batch.lookups)
	for idx := range found {
		if idx < len(batch.indexes) {
			titles[batch.indexes[idx]] = found[idx]
		}
	}

	c.storeTTLTitles(batch.lookups, found, err == nil, time.Now())

	if err != nil {
		return oops.In("cli").With("operation", "read_session_titles").Wrap(err)
	}

	return nil
}

func (c *titleCache) storeTTLTitles(
	lookups []aht.Session,
	found []string,
	complete bool,
	fetchedAt time.Time,
) {
	if len(found) == 0 {
		return
	}

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	if c.ttlCache == nil {
		c.ttlCache = make(map[string]ttlTitleEntry, len(lookups))
	}

	for idx, lookup := range lookups {
		if idx >= len(found) {
			break
		}

		title := found[idx]
		if !complete && strings.TrimSpace(title) == "" {
			continue
		}

		c.ttlCache[ttlTitleKey(lookup)] = ttlTitleEntry{
			title:     title,
			fetchedAt: fetchedAt,
		}
	}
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
	c.cacheMu.Lock()
	if c.restored {
		c.cacheMu.Unlock()

		return
	}

	c.restored = true
	c.cacheMu.Unlock()

	loaded := loadSessionTitles(sessionTitlesPath())
	if len(loaded) == 0 {
		return
	}

	c.cacheMu.Lock()
	if c.cache == nil {
		c.cache = loaded
	} else {
		for key, entry := range loaded {
			if _, exists := c.cache[key]; !exists {
				c.cache[key] = entry
			}
		}
	}
	c.cacheMu.Unlock()
}

func (c *titleCache) persist(ctx context.Context) {
	path := sessionTitlesPath()
	if path == "" {
		return
	}

	c.cacheMu.Lock()
	snapshot := make(map[string]titleState, len(c.cache))
	maps.Copy(snapshot, c.cache)
	c.cacheMu.Unlock()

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
	if usesTTLTitleCache(lookup) {
		title, err := c.ttlTitle(ctx, lookup)

		return title, false, err
	}

	info, statErr := os.Lstat(lookup.SessionPath)
	if statErr != nil || !info.Mode().IsRegular() {
		title, err := c.ttlTitle(ctx, lookup)

		return title, false, err
	}

	stamp := newSessionNameStamp(info)
	key := titleCacheKey(lookup)

	c.cacheMu.Lock()
	cached, ok := c.cache[key]
	c.cacheMu.Unlock()

	if ok && cached.stamp == stamp {
		return cached.title, false, nil
	}

	updated := false

	value, err, _ := c.inflight.Do(key, func() (any, error) {
		title, err := readSessionTitle(ctx, lookup)
		if err != nil {
			return title, err
		}

		c.cacheMu.Lock()
		if c.cache == nil {
			c.cache = make(map[string]titleState)
		}

		c.cache[key] = titleState{stamp: stamp, title: title}
		c.cacheMu.Unlock()

		updated = true

		return title, nil
	})

	title, _ := value.(string)

	return title, updated, err
}

func (c *titleCache) ttlTitle(ctx context.Context, lookup aht.Session) (string, error) {
	key := ttlTitleKey(lookup)

	c.cacheMu.Lock()
	if entry, ok := c.ttlCache[key]; ok && time.Since(entry.fetchedAt) < dynamicTitleTTL {
		c.cacheMu.Unlock()

		return entry.title, nil
	}
	c.cacheMu.Unlock()

	value, err, _ := c.inflight.Do("ttl\x00"+key, func() (any, error) {
		title, readErr := readSessionTitle(ctx, lookup)
		if readErr == nil || strings.TrimSpace(title) != "" {
			c.storeTTLTitles([]aht.Session{lookup}, []string{title}, readErr == nil, time.Now())
		}

		return title, readErr
	})

	title, _ := value.(string)

	return title, err
}

func readSessionTitle(ctx context.Context, lookup aht.Session) (string, error) {
	found, err := aht.SessionTitles(ctx, []aht.Session{lookup})
	if err != nil {
		return found[0], oops.In("cli").With("operation", "read_session_titles").Wrap(err)
	}

	return found[0], nil
}

func (c *titleCache) retain(lookups []aht.Session) bool {
	currentFile := make(map[string]bool, len(lookups))
	currentTTL := make(map[string]bool, len(lookups))

	for _, lookup := range lookups {
		currentTTL[ttlTitleKey(lookup)] = true
		if !usesTTLTitleCache(lookup) {
			currentFile[titleCacheKey(lookup)] = true
		}
	}

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	removed := false

	for key := range c.cache {
		if !currentFile[key] {
			delete(c.cache, key)

			removed = true
		}
	}

	for key := range c.ttlCache {
		if !currentTTL[key] {
			delete(c.ttlCache, key)
		}
	}

	return removed
}

func usesTTLTitleCache(lookup aht.Session) bool {
	if lookup.SessionPath == "" {
		return true
	}

	// Harnesses whose titles live in a database, index, directory, or RPC API rather than
	// the transcript file at SessionPath cannot be invalidated by a regular file stamp.
	switch lookup.Harness {
	case aht.HarnessCodex,
		aht.HarnessAgy,
		aht.HarnessKilo,
		aht.HarnessCrush,
		aht.HarnessGoose,
		aht.HarnessCline,
		aht.HarnessOpenClaw,
		aht.HarnessHermes,
		aht.HarnessOpenCode,
		aht.HarnessAmp,
		aht.HarnessKimiCode:
		return true
	case aht.HarnessClaude,
		aht.HarnessCursor,
		aht.HarnessCopilot,
		aht.HarnessGrok,
		aht.HarnessPi,
		aht.HarnessOmp,
		aht.HarnessDroid,
		aht.HarnessQwen,
		aht.HarnessPrimeAgent:
		return false
	default:
		return false
	}
}

func ttlTitleKey(lookup aht.Session) string {
	return string(lookup.Harness) + "\x00" + lookup.SessionID
}

func titleCacheKey(lookup aht.Session) string {
	return string(lookup.Harness) + "\x00" + lookup.SessionID + "\x00" + lookup.SessionPath
}

func sessionTitlesPath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" || !filepath.IsAbs(dir) {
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
