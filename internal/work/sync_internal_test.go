package work

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/zigai/sesh/internal/task"
)

var (
	syncedAt  = time.Unix(1_800_000_000, 0)
	startedAt = syncedAt.Add(-time.Hour).Unix()
)

func linkedItem(prs ...PRLink) Item {
	item := EmptyItem()
	item.ID = "w1"
	item.Conversation = "c1"
	item.Resume = []string{"claude", "--resume", "c1"}
	item.Directory = "/code/shop"
	item.Branch = "fix"
	item.CreatedAtUnix = startedAt
	item.PRs = append(item.PRs, prs...)

	return item
}

func prOpenedBeforeStart(number int, state task.PRState, source LinkSource) PRLink {
	link := PRLink{
		Number:        number,
		State:         state,
		URL:           "",
		Issues:        []int{},
		Source:        source,
		CreatedAtUnix: startedAt - 60,
		EndedAtUnix:   0,
	}
	if link.Ended() {
		link.EndedAtUnix = startedAt + 60
	}

	return link
}

func synced(item Item, found ...PRLink) Item {
	state := State{Version: Version, LastID: 1, Items: []Item{item}}
	state.apply(
		map[string]refresh{
			item.ID: {directory: item.Directory, branch: item.Branch, found: found},
		},
		syncedAt,
	)

	return state.Items[0]
}

func TestAnOpenPullRequestThatMergesFinishesTheItem(t *testing.T) {
	for _, ended := range []task.PRState{task.PRMerged, task.PRClosed} {
		item := synced(
			linkedItem(prOpenedBeforeStart(4, task.PROpen, LinkSourceBranch)),
			prOpenedBeforeStart(4, ended, ""),
		)

		if !item.Finished() || item.FinishedBy != FinishReasonByPR ||
			item.PRs[0].Source != LinkSourceBranch {
			t.Errorf(
				"after the pull request was %s, item = %+v, want it finished by its pull request",
				ended,
				item,
			)
		}
	}
}

func TestABranchPullRequestOpenedAndMergedBetweenSyncsFinishesTheItem(t *testing.T) {
	item := synced(linkedItem(), prOpenedBeforeStart(4, task.PRMerged, ""))

	if !item.Finished() || item.FinishedBy != FinishReasonByPR || len(item.LinkedPRs()) != 1 ||
		item.PRs[0].Source != LinkSourceBranch {
		t.Errorf(
			"item = %+v, want the merged pull request linked and the item finished by it",
			item,
		)
	}
}

func TestABranchPullRequestThatEndedBeforeTheConversationIsNotLinked(t *testing.T) {
	old := prOpenedBeforeStart(4, task.PRMerged, "")
	old.CreatedAtUnix, old.EndedAtUnix = startedAt-7200, startedAt-3600

	if item := synced(linkedItem(), old); item.Finished() || len(item.PRs) != 0 {
		t.Errorf("item = %+v, want the earlier pull request unlinked and the item open", item)
	}
}

func TestABranchPullRequestOpenedAfterTheLastTurnIsNotLinked(t *testing.T) {
	quiet := linkedItem()
	quiet.TurnAtUnix = startedAt + 60

	later := prOpenedBeforeStart(4, task.PROpen, "")
	later.CreatedAtUnix = startedAt + 600

	if item := synced(quiet, later); len(item.PRs) != 0 {
		t.Errorf(
			"item = %+v, want a pull request opened after the conversation went quiet unlinked",
			item,
		)
	}
}

func TestALinkedPullRequestOutsideTheConversationIsStillRefreshed(t *testing.T) {
	linked := prOpenedBeforeStart(4, task.PROpen, LinkSourceUser)
	linked.CreatedAtUnix = startedAt - 7200

	quiet := linkedItem(linked)
	quiet.TurnAtUnix = startedAt - 3600

	refreshed := prOpenedBeforeStart(4, task.PROpen, "")
	refreshed.CreatedAtUnix, refreshed.URL = startedAt-7200, "https://example.test/pull/4"

	if item := synced(
		quiet,
		refreshed,
	); item.PRs[0].URL != refreshed.URL ||
		item.PRs[0].Source != LinkSourceUser {
		t.Errorf("item = %+v, want #4 refreshed and still linked by the user", item)
	}
}

func TestAPullRequestThatEndedBeforeTheLatestPromptDoesNotFinishTheItem(t *testing.T) {
	prompted := linkedItem(prOpenedBeforeStart(4, task.PROpen, LinkSourceBranch))
	prompted.PromptAtUnix = startedAt + 120

	if item := synced(
		prompted,
		prOpenedBeforeStart(4, task.PRMerged, ""),
	); item.Finished() ||
		item.PRs[0].State != task.PRMerged {
		t.Errorf(
			"item = %+v, want the pull request merged and the item open after a later prompt",
			item,
		)
	}
}

func TestAPromptThatFollowedTheMergeReopensAnItemTheSyncFinishedFirst(t *testing.T) {
	item := linkedItem(prOpenedBeforeStart(4, task.PROpen, LinkSourceBranch))
	item.Harness = "claude"

	finished := synced(item, prOpenedBeforeStart(4, task.PRMerged, ""))
	if !finished.Finished() || finished.FinishedBy != FinishReasonByPR {
		t.Fatalf("item = %+v, want it finished by its pull request", finished)
	}

	state := State{Version: Version, LastID: 1, Items: []Item{finished}}
	prompt := time.Unix(startedAt+120, 0)
	seen := []Sighting{{
		Harness: "claude", Conversation: "c1", Resume: []string{"claude"}, Directory: "/code/shop",
		PromptAt: prompt,
	}}

	state.Observe(
		seen,
		syncedAt.Add(time.Second),
		func(string) (string, string) { return "fix", "" },
	)

	if state.Items[0].Finished() {
		t.Errorf("item = %+v, want it open after a prompt that followed the merge", state.Items[0])
	}
}

func TestAResumedItemWhosePullRequestEndedBeforeIsNotFinishedAgain(t *testing.T) {
	state := State{
		Version: Version,
		LastID:  1,
		Items:   []Item{linkedItem(prOpenedBeforeStart(4, task.PRMerged, LinkSourceBranch))},
	}
	state.Items[0].FinishedAtUnix, state.Items[0].FinishedBy = startedAt+90, FinishReasonByPR

	if err := state.Reopen("w1", time.Unix(startedAt+600, 0)); err != nil {
		t.Fatalf("Reopen() error = %v", err)
	}

	if item := synced(state.Items[0], prOpenedBeforeStart(4, task.PRMerged, "")); item.Finished() {
		t.Errorf("item = %+v, want it open after it was resumed", item)
	}
}

func TestATaskItemIsNeitherLinkedNorFinishedBySync(t *testing.T) {
	inTask := linkedItem(prOpenedBeforeStart(4, task.PROpen, LinkSourceUser))
	inTask.Task = "t3"

	if item := synced(
		inTask,
		prOpenedBeforeStart(4, task.PRMerged, ""),
		prOpenedBeforeStart(7, task.PRMerged, ""),
	); item.Finished() || len(item.PRs) != 1 ||
		item.PRs[0].Ended() {
		t.Errorf("item = %+v, want the task's item left to the task ledger", item)
	}
}

func TestAPinnedItemStaysOpenWhenItsPullRequestEnds(t *testing.T) {
	pinned := linkedItem(prOpenedBeforeStart(4, task.PROpen, LinkSourceBranch))
	pinned.PinnedAtUnix = syncedAt.Unix()

	if item := synced(pinned, prOpenedBeforeStart(4, task.PRMerged, "")); item.Finished() {
		t.Errorf("item = %+v, want a pinned item open", item)
	}
}

func TestAnItemWithAnOpenLinkedPullRequestStaysOpen(t *testing.T) {
	item := synced(
		linkedItem(
			prOpenedBeforeStart(4, task.PROpen, LinkSourceBranch),
			prOpenedBeforeStart(9, task.PROpen, LinkSourceUser),
		),
		prOpenedBeforeStart(4, task.PRMerged, ""),
		prOpenedBeforeStart(9, task.PROpen, ""),
	)

	if item.Finished() {
		t.Errorf("item = %+v, want it open while #9 is open", item)
	}
}

func TestAnUnlinkedPullRequestIsNotLinkedAgainOrCounted(t *testing.T) {
	item := synced(
		linkedItem(
			prOpenedBeforeStart(4, task.PROpen, LinkSourceDismissed),
			prOpenedBeforeStart(9, task.PROpen, LinkSourceUser),
		),
		prOpenedBeforeStart(4, task.PROpen, ""),
		prOpenedBeforeStart(9, task.PRMerged, ""),
	)

	if item.PRs[0].Source != LinkSourceDismissed || !item.Finished() {
		t.Errorf("item = %+v, want #4 still unlinked and the item finished by #9", item)
	}
}

func TestABranchChangeKeepsTheEarlierPullRequestLinked(t *testing.T) {
	state := State{
		Version: Version,
		LastID:  1,
		Items:   []Item{linkedItem(prOpenedBeforeStart(4, task.PROpen, LinkSourceBranch))},
	}
	state.apply(
		map[string]refresh{
			"w1": {
				directory: "/code/shop",
				branch:    "next",
				found:     []PRLink{prOpenedBeforeStart(7, task.PROpen, "")},
			},
		},
		syncedAt,
	)

	if linked := state.Items[0].LinkedPRs(); len(linked) != 2 || state.Items[0].Branch != "next" {
		t.Errorf("item = %+v, want #4 and #7 linked on branch next", state.Items[0])
	}
}

func TestGitHubPullRequestTimesBecomeTheLinkLifetime(t *testing.T) {
	//nolint:lll // Multi-line raw string: PR JSON fixture content must stay byte-identical.
	const listed = `[
		{"number": 1, "state": "MERGED", "createdAt": "2027-01-15T08:00:00Z", "mergedAt": "2027-01-15T10:00:00Z", "closedAt": "2027-01-15T10:00:00Z"},
		{"number": 2, "state": "CLOSED", "createdAt": "2027-01-15T08:00:00Z", "mergedAt": null, "closedAt": "2027-01-15T09:00:00Z"},
		{"number": 3, "state": "OPEN", "createdAt": "2027-01-15T08:00:00Z", "mergedAt": null, "closedAt": null}
	]`

	var decoded []ghPR
	if err := json.Unmarshal([]byte(listed), &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}

	opened := time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC).Unix()
	want := [][2]int64{{opened, opened + 7200}, {opened, opened + 3600}, {opened, 0}}

	for index, pr := range decoded {
		if link := pr.link(); link.CreatedAtUnix != want[index][0] ||
			link.EndedAtUnix != want[index][1] {
			t.Errorf(
				"#%d lifetime = %d..%d, want %d..%d",
				pr.Number,
				link.CreatedAtUnix,
				link.EndedAtUnix,
				want[index][0],
				want[index][1],
			)
		}
	}
}

func finishedAt(id string, at time.Time, dir string) Item {
	item := linkedItem()
	item.ID, item.Conversation, item.Directory = id, id, dir
	item.FinishedAtUnix, item.FinishedBy = at.Unix(), FinishReasonByUser

	return item
}

func TestSyncDropsItemsFinishedLongerThanTheRetentionAgo(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "state", "work.json"))
	now := time.Now()

	open := linkedItem()
	open.ID, open.Directory, open.CreatedAtUnix, open.Task = "w3", dir, now.Add(-2*finishedRetention).
		Unix(),
		"t1"

	items := []Item{
		finishedAt("w1", now.Add(-finishedRetention-time.Hour), dir),
		finishedAt("w2", now.Add(-finishedRetention+time.Hour), dir),
		open,
	}

	if _, err := store.Update(t.Context(), func(state *State) error {
		state.Items = items

		return nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	changed, err := Sync(t.Context(), store, &PRLookupLog{})
	if err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	state, err := store.Load(t.Context())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	kept := make([]string, 0, len(state.Items))
	for _, item := range state.Items {
		kept = append(kept, item.ID)
	}

	if !changed || !reflect.DeepEqual(kept, []string{"w2", "w3"}) {
		t.Errorf("Sync() changed = %t, kept %v, want true and [w2 w3]", changed, kept)
	}
}

func TestSyncKeepsAnUnfinishedItemWhoseDirectoryIsMissing(t *testing.T) {
	base := t.TempDir()
	store := NewStore(filepath.Join(base, "state", "work.json"))

	item := linkedItem()
	item.Directory, item.Task = filepath.Join(base, "removed-worktree"), "t1"

	if _, err := store.Update(t.Context(), func(state *State) error {
		state.Items = []Item{item}

		return nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	if _, err := Sync(t.Context(), store, &PRLookupLog{}); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	state, err := store.Load(t.Context())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if kept, found := state.Find(item.ID); !found || !same(kept, item) {
		t.Errorf("Sync() left %+v (found %t), want %+v", kept, found, item)
	}
}

func logRecords(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()

	var records []map[string]any

	for line := range strings.Lines(logs.String()) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}

		records = append(records, record)
	}

	return records
}

func runSyncTicks(t *testing.T, store Store, count int) []map[string]any {
	t.Helper()

	var logs bytes.Buffer

	ctx, cancel := context.WithCancel(zerolog.New(&logs).WithContext(t.Context()))

	ticks := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		syncOnTicks(ctx, store, ticks)
		close(done)
	}()

	for range count {
		ticks <- time.Now()
	}

	// The loop takes the next tick only after the previous sync, so this send waits for the last one.
	ticks <- time.Now()

	cancel()
	<-done

	return logRecords(t, &logs)
}

func TestRepeatedSyncFailuresLogOneDegradedRecord(t *testing.T) {
	records := runSyncTicks(t, NewStore("relative/private/work.json"), 3)

	want := map[string]any{
		"level":        "warn",
		"component":    "work",
		"operation":    "sync_work",
		"status":       "degraded",
		"reason":       "work_sync_failed",
		"message":      "periodic work sync failed",
		"error":        "work state path must be absolute and clean",
		"error_code":   "work_state_failed",
		"error_domain": "work",
		"error_step":   "load_work",
	}
	if len(records) != 1 || !reflect.DeepEqual(records[0], want) {
		t.Errorf("records = %#v, want only %#v", records, want)
	}
}

func TestSuccessfulSyncsLogNothing(t *testing.T) {
	if records := runSyncTicks(
		t,
		NewStore(filepath.Join(t.TempDir(), "state", "work.json")),
		2,
	); len(
		records,
	) != 0 {
		t.Errorf("records = %#v, want none", records)
	}
}

func installGH(t *testing.T, script string) {
	t.Helper()

	bin := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(bin, "gh"),
		[]byte("#!/bin/sh\n"+script),
		0o700,
	); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func repoWithoutRemote(t *testing.T, name string) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), name)

	init := exec.CommandContext(t.Context(), "git", "init", "--quiet", "-b", "fix", dir)
	if output, err := init.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}

	return dir
}

func addTestRemote(t *testing.T, dir string) {
	t.Helper()

	command := exec.CommandContext(
		t.Context(),
		"git",
		"-C",
		dir,
		"remote",
		"add",
		"origin",
		"https://example.test/org/repo.git",
	)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v: %s", err, output)
	}
}

func TestAFailingPullRequestLookupInOneRepositoryStillLinksTheNextOne(t *testing.T) {
	installGH(t, `case "$PWD" in */local-only) echo 'no git remotes found' >&2; exit 1 ;; esac
printf '%s' '[{"number":9,"state":"OPEN","url":"https://example.test/pull/9","isCrossRepository":false}]'
`)

	local := linkedItem()
	local.Directory = repoWithoutRemote(t, "local-only")
	addTestRemote(t, local.Directory)

	hosted := linkedItem()
	hosted.ID, hosted.Conversation, hosted.Resume = "w2", "c2", []string{"claude", "--resume", "c2"}
	hosted.Directory = repoWithoutRemote(t, "hosted")
	addTestRemote(t, hosted.Directory)

	store := NewStore(filepath.Join(t.TempDir(), "state", "work.json"))
	if _, err := store.Update(t.Context(), func(state *State) error {
		state.Items = []Item{local, hosted}

		return nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	if _, err := Sync(t.Context(), store, &PRLookupLog{}); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}

	state, err := store.Load(t.Context())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	linked := map[string][]int{}

	for _, item := range state.Items {
		for _, pr := range item.LinkedPRs() {
			linked[item.ID] = append(linked[item.ID], pr.Number)
		}
	}

	if want := map[string][]int{"w2": {9}}; !reflect.DeepEqual(linked, want) {
		t.Errorf("linked pull requests = %v, want %v", linked, want)
	}
}

func TestAMissingGHStopsPullRequestLookupsForLaterItems(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	first := linkedItem(prOpenedBeforeStart(5, task.PROpen, LinkSourceBranch))
	first.Directory = t.TempDir()

	second := first
	second.ID, second.Directory = "w2", t.TempDir()

	lookups := 0

	refreshItems(
		t.Context(),
		[]Item{first, second},
		func(ctx context.Context, item Item, branch string) ([]PRLink, error) {
			lookups++

			return newPRFinder().find(ctx, item, branch)
		},
	)

	if lookups != 1 {
		t.Errorf("pull request lookups = %d, want 1 when gh is not installed", lookups)
	}
}

func TestSyncReportsPullRequestLookupFailuresToItsLog(t *testing.T) {
	item := linkedItem()
	item.Directory = repoWithoutRemote(t, "hosted")
	addTestRemote(t, item.Directory)

	store := NewStore(filepath.Join(t.TempDir(), "state", "work.json"))
	if _, err := store.Update(t.Context(), func(state *State) error {
		state.Items = []Item{item}

		return nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	var (
		logs  bytes.Buffer
		prLog PRLookupLog
	)

	ctx := zerolog.New(&logs).WithContext(t.Context())

	sync := func() {
		t.Helper()

		if _, err := Sync(ctx, store, &prLog); err != nil {
			t.Fatalf("Sync() error = %v, want pull request failures kept out of it", err)
		}
	}

	installGH(t, "echo 'gh exploded' >&2; exit 1\n")
	sync()
	sync()
	installGH(t, "printf '[]'\n")
	sync()

	records := logRecords(t, &logs)
	if len(records) != 2 ||
		records[0]["reason"] != "pr_refresh_failed" ||
		records[1]["status"] != "recovered" {
		t.Errorf("records = %#v, want one pr_refresh_failed record then one recovery", records)
	}
}
