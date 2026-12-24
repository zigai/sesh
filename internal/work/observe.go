package work

import (
	"slices"
	"time"
)

type Sighting struct {
	Harness      string
	Conversation string
	SessionPath  string
	Resume       []string
	Title        string
	Directory    string
	Project      string
	Task         string
	Server       string
	Pane         string
	PanePID      int
	TurnAt       time.Time
	PromptAt     time.Time
}

type Checkout func(dir string) (branch, project string)

func (s *State) Observe(sightings []Sighting, now time.Time, checkout Checkout) bool {
	changed := false

	for _, seen := range sightings {
		if seen.Conversation == "" || len(seen.Resume) == 0 || seen.Directory == "" {
			continue
		}

		index := s.match(seen)
		if index < 0 {
			item := EmptyItem()
			item.ID = s.NextID()
			item.CreatedAtUnix = now.Unix()
			s.Items = append(s.Items, item)
			index = len(s.Items) - 1
		}

		updated := apply(s.Items[index], seen, now, checkout)
		if !same(updated, s.Items[index]) {
			s.Items[index] = updated
			changed = true
		}
	}

	return changed
}

func (s *State) changedBy(sightings []Sighting, now time.Time) bool {
	noopCheckout := func(string) (string, string) { return "", "" }

	for _, seen := range sightings {
		if seen.Conversation == "" || len(seen.Resume) == 0 || seen.Directory == "" {
			continue
		}

		index := s.match(seen)
		if index < 0 {
			return true
		}

		updated := apply(s.Items[index], seen, now, noopCheckout)
		if !same(updated, s.Items[index]) {
			return true
		}
	}

	return false
}

func (s *State) match(seen Sighting) int {
	if index := slices.IndexFunc(s.Items, func(item Item) bool {
		return item.Harness == seen.Harness && item.Conversation == seen.Conversation
	}); index >= 0 {
		return index
	}

	latest := -1

	for index, item := range s.Items {
		if continuesItem(item, seen) &&
			(latest < 0 || item.TurnAtUnix > s.Items[latest].TurnAtUnix) {
			latest = index
		}
	}

	return latest
}

func apply(item Item, seen Sighting, now time.Time, checkout Checkout) Item {
	if item.Conversation == "" || item.Directory != seen.Directory {
		item.Branch, item.Project = checkout(seen.Directory)
	}

	if reopenedBy(item, seen) {
		item = item.reopened(now)
	}

	item.Harness = seen.Harness
	item.Conversation = seen.Conversation
	item.SessionPath = seen.SessionPath
	item.Resume = slices.Clone(seen.Resume)
	item.Directory = seen.Directory
	item.Task = seen.Task
	item.Server = seen.Server
	item.Pane = seen.Pane
	item.PanePID = seen.PanePID

	if seen.Project != "" {
		item.Project = seen.Project
	}

	if seen.Title != "" {
		item.Title = seen.Title
	}

	if turn := seen.TurnAt.Unix(); !seen.TurnAt.IsZero() && turn > item.TurnAtUnix {
		item.TurnAtUnix = turn
	}

	item.PromptAtUnix = max(item.PromptAtUnix, unixOrZero(seen.PromptAt))

	return item
}

func continuesItem(item Item, seen Sighting) bool {
	return !item.Finished() && item.Harness == seen.Harness && item.Server == seen.Server &&
		item.Pane == seen.Pane && item.PanePID == seen.PanePID && item.Directory == seen.Directory
}

func reopenedBy(item Item, seen Sighting) bool {
	moved := item.Server != seen.Server || item.Pane != seen.Pane || item.PanePID != seen.PanePID

	return item.Finished() && (moved || unixOrZero(seen.PromptAt) > item.promptedAfter())
}

// promptedAfter is when a prompt starts to count as new. A pull request finishes an item by its
// end time, not by the time a sync noticed it, as in endedByPRs.
func (i Item) promptedAfter() int64 {
	if i.FinishedBy == FinishReasonByPR {
		if ended := i.latestPREnd(); ended > 0 {
			return ended
		}
	}

	return i.FinishedAtUnix
}

func same(a Item, b Item) bool {
	return sameMetadata(a, b) &&
		sameLocation(a, b) &&
		sameTimestamps(a, b) &&
		slices.Equal(a.Resume, b.Resume) &&
		slices.EqualFunc(a.PRs, b.PRs, samePRLink)
}

func sameMetadata(a Item, b Item) bool {
	return a.ID == b.ID &&
		a.Harness == b.Harness &&
		a.Conversation == b.Conversation &&
		a.SessionPath == b.SessionPath &&
		a.Title == b.Title &&
		a.FinishedBy == b.FinishedBy
}

func sameLocation(a Item, b Item) bool {
	return a.Directory == b.Directory &&
		a.Project == b.Project &&
		a.Branch == b.Branch &&
		a.Task == b.Task &&
		a.Server == b.Server &&
		a.Pane == b.Pane &&
		a.PanePID == b.PanePID
}

func sameTimestamps(a Item, b Item) bool {
	return a.CreatedAtUnix == b.CreatedAtUnix &&
		a.TurnAtUnix == b.TurnAtUnix &&
		a.PromptAtUnix == b.PromptAtUnix &&
		a.PinnedAtUnix == b.PinnedAtUnix &&
		a.FinishedAtUnix == b.FinishedAtUnix &&
		a.ReopenedAtUnix == b.ReopenedAtUnix &&
		a.UnseenAtUnix == b.UnseenAtUnix
}

func samePRLink(a PRLink, b PRLink) bool {
	return a.Number == b.Number &&
		a.State == b.State &&
		a.URL == b.URL &&
		a.Source == b.Source &&
		a.CreatedAtUnix == b.CreatedAtUnix &&
		a.EndedAtUnix == b.EndedAtUnix &&
		slices.Equal(a.Issues, b.Issues)
}
