package restore

import (
	"fmt"
	"slices"

	"github.com/zigai/sesh/internal/snapshot/model"
)

type Step interface {
	ID() string
	DependsOn() []string
	step()
}

type stepBase struct {
	id        string
	dependsOn []string
}

type CreateSessionStep struct {
	stepBase

	SessionID            string           `json:"sessionId"`
	Name                 model.Bytes      `json:"name"`
	Directory            model.Bytes      `json:"directory"`
	Group                string           `json:"group,omitempty"`
	GroupName            model.Bytes      `json:"groupName,omitempty"`
	GroupLeaderSessionID string           `json:"groupLeaderSessionId,omitempty"`
	InitialWindowID      string           `json:"initialWindowId,omitempty"`
	InitialWindowName    model.Bytes      `json:"initialWindowName,omitempty"`
	InitialWindowIndex   int              `json:"initialWindowIndex,omitempty"`
	InitialPaneID        string           `json:"initialPaneId,omitempty"`
	Width                int              `json:"width,omitempty"`
	Height               int              `json:"height,omitempty"`
	BootstrapWindow      bool             `json:"bootstrapWindow,omitempty"`
	Options              []model.Option   `json:"options,omitempty"`
	Environment          []model.Variable `json:"environment,omitempty"`
}

type PlaceInitialWindowStep struct {
	stepBase

	SessionID string `json:"sessionId"`
	WindowID  string `json:"windowId,omitempty"`
	Index     int    `json:"index"`
}

type CreateWindowStep struct {
	stepBase

	WindowID       string         `json:"windowId"`
	OwnerSessionID string         `json:"ownerSessionId"`
	OwnerGroupID   string         `json:"ownerGroupId,omitempty"`
	Index          int            `json:"index"`
	Name           model.Bytes    `json:"name"`
	InitialPaneID  string         `json:"initialPaneId"`
	Width          int            `json:"width,omitempty"`
	Height         int            `json:"height,omitempty"`
	Options        []model.Option `json:"options,omitempty"`
}

type SplitPaneStep struct {
	stepBase

	PaneID        string         `json:"paneId"`
	WindowID      string         `json:"windowId"`
	TargetPaneID  string         `json:"targetPaneId"`
	Axis          string         `json:"axis"`
	Width         int            `json:"width"`
	Height        int            `json:"height"`
	SubtreeWidth  int            `json:"subtreeWidth"`
	SubtreeHeight int            `json:"subtreeHeight"`
	Directory     model.Bytes    `json:"directory"`
	Title         model.Bytes    `json:"title"`
	Options       []model.Option `json:"options,omitempty"`
	Launch        model.Launch   `json:"launch"`
	Terminal      model.Terminal `json:"terminal"`
}

type LinkWindowStep struct {
	stepBase

	SessionID string      `json:"sessionId"`
	WindowID  string      `json:"windowId"`
	Index     int         `json:"index"`
	Flags     model.Bytes `json:"flags,omitempty"`
	Active    bool        `json:"active"`
	Last      bool        `json:"last"`
}

type CloseBootstrapWindowStep struct {
	stepBase

	SessionID string `json:"sessionId"`
}

type ApplyLayoutStep struct {
	stepBase

	WindowID string       `json:"windowId"`
	Layout   model.Layout `json:"layout"`
	Width    int          `json:"width"`
	Height   int          `json:"height"`
}

type SelectPaneStep struct {
	stepBase

	WindowID   string `json:"windowId"`
	PaneID     string `json:"paneId"`
	LastPaneID string `json:"lastPaneId,omitempty"`
}

type ApplyZoomStep struct {
	stepBase

	WindowID string `json:"windowId"`
	PaneID   string `json:"paneId"`
}

type SelectWindowStep struct {
	stepBase

	SessionID      string `json:"sessionId"`
	ActiveWindowID string `json:"activeWindowId"`
	ActiveIndex    int    `json:"activeIndex"`
	LastWindowID   string `json:"lastWindowId,omitempty"`
	LastIndex      int    `json:"lastIndex"`
}

type SetPaneTitleStep struct {
	stepBase

	WindowID string      `json:"windowId"`
	PaneID   string      `json:"paneId"`
	Title    model.Bytes `json:"title"`
}

type splitPlan struct {
	newPaneID     string
	targetPaneID  string
	axis          string
	subtreeWidth  int
	subtreeHeight int
}

type entityIndexes struct {
	sessionsByID   map[string]model.Session
	windowsByID    map[string]model.Window
	panesByID      map[string]model.Pane
	panesByWindow  map[string][]model.Pane
	linksBySession map[string][]model.Link
	windowLinks    map[string][]model.Link
}

type groupRoles struct {
	leaderOf   map[string]string
	isFollower map[string]bool
	groupOf    map[string]string
	nameOf     map[string]model.Bytes
}

type windowOwnership struct {
	ownerSession       map[string]string
	ownerGroup         map[string]string
	initialWindowOf    map[string]string
	initialWindowIndex map[string]int
}

type stepRegistry struct {
	sessionStepID        map[string]string
	sessionReadyStepID   map[string]string
	windowStepID         map[string]string
	paneStepID           map[string]string
	handledLinks         map[linkSlotKey]bool
	linkStepIDs          map[string][]string
	closeBootstrapStepID map[string]string
	windowFinalStepID    map[string]string
}

type linkSlotKey struct {
	session string
	window  string
	index   int
}

type stepPlanner struct {
	graph     model.Manifest
	idx       entityIndexes
	roles     groupRoles
	own       windowOwnership
	initPanes map[string]string
	splitsOf  map[string][]splitPlan
	reg       *stepRegistry
}

func (s *stepBase) ID() string {
	return s.id
}

func (s *stepBase) DependsOn() []string {
	return s.dependsOn
}

func (*CreateSessionStep) step() {}

func (*PlaceInitialWindowStep) step() {}

func (*CreateWindowStep) step() {}

func (*SplitPaneStep) step() {}

func (*LinkWindowStep) step() {}

func (*CloseBootstrapWindowStep) step() {}

func (*ApplyLayoutStep) step() {}

func (*SelectPaneStep) step() {}

func (*ApplyZoomStep) step() {}

func (*SelectWindowStep) step() {}

func (*SetPaneTitleStep) step() {}

func cloneBytes(b model.Bytes) model.Bytes {
	if b == nil {
		return nil
	}

	return slices.Clone(b)
}

func cloneOptions(opts []model.Option) []model.Option {
	if opts == nil {
		return nil
	}

	c := make([]model.Option, len(opts))
	for i, opt := range opts {
		c[i] = model.Option{
			Scope:     opt.Scope,
			Name:      cloneBytes(opt.Name),
			Value:     cloneBytes(opt.Value),
			Present:   opt.Present,
			Inherited: opt.Inherited,
		}
	}

	return c
}

func cloneVariables(vars []model.Variable) []model.Variable {
	if vars == nil {
		return nil
	}

	c := make([]model.Variable, len(vars))
	for i, v := range vars {
		c[i] = model.Variable{
			Name:   cloneBytes(v.Name),
			Value:  cloneBytes(v.Value),
			State:  v.State,
			Hidden: v.Hidden,
		}
	}

	return c
}

func cloneLayout(l model.Layout) model.Layout {
	c := model.Layout{
		Width:    l.Width,
		Height:   l.Height,
		Left:     l.Left,
		Top:      l.Top,
		Pane:     l.Pane,
		Axis:     l.Axis,
		Children: nil,
	}

	if len(l.Children) > 0 {
		c.Children = make([]model.Layout, len(l.Children))
		for i, child := range l.Children {
			c.Children[i] = cloneLayout(child)
		}
	}

	return c
}

func cloneLaunch(l model.Launch) model.Launch {
	var args []model.Bytes
	if l.Arguments != nil {
		args = make([]model.Bytes, len(l.Arguments))
		for i, a := range l.Arguments {
			args[i] = cloneBytes(a)
		}
	}

	return model.Launch{
		Executable:  cloneBytes(l.Executable),
		Arguments:   args,
		Directory:   cloneBytes(l.Directory),
		Environment: cloneVariables(l.Environment),
		Birth:       cloneBytes(l.Birth),
		Recovery:    l.Recovery,
		Reason:      l.Reason,
	}
}

func cloneTerminal(t model.Terminal) model.Terminal {
	return model.Terminal{
		Alternate: t.Alternate,
		Mode:      t.Mode,
		History:   t.History,
		CursorX:   t.CursorX,
		CursorY:   t.CursorY,
		Artifact:  t.Artifact,
	}
}

func newStep(id string, deps []string) stepBase {
	deps = slices.Clone(deps)
	slices.Sort(deps)
	deps = slices.Compact(deps)

	return stepBase{id: id, dependsOn: deps}
}

func firstLeaf(node model.Layout) string {
	if node.Pane != "" {
		return node.Pane
	}

	if len(node.Children) > 0 {
		return firstLeaf(node.Children[0])
	}

	return ""
}

func remainingSpan(n model.Layout, startIndex int) (int, int) {
	if n.Axis == "x" {
		width := 0
		for j := startIndex; j < len(n.Children); j++ {
			width += n.Children[j].Width
			if j > startIndex {
				width++
			}
		}

		return width, n.Height
	}

	height := 0
	for j := startIndex; j < len(n.Children); j++ {
		height += n.Children[j].Height
		if j > startIndex {
			height++
		}
	}

	return n.Width, height
}

func decomposeLayout(node model.Layout) (string, []splitPlan) {
	initial := firstLeaf(node)

	var splits []splitPlan

	var walk func(n model.Layout)

	walk = func(n model.Layout) {
		if n.Pane != "" || len(n.Children) < 2 {
			return
		}

		for i := 1; i < len(n.Children); i++ {
			subW, subH := remainingSpan(n, i)
			splits = append(splits, splitPlan{
				newPaneID:     firstLeaf(n.Children[i]),
				targetPaneID:  firstLeaf(n.Children[i-1]),
				axis:          n.Axis,
				subtreeWidth:  subW,
				subtreeHeight: subH,
			})
		}

		for _, child := range n.Children {
			walk(child)
		}
	}

	walk(node)

	return initial, splits
}

func buildEntityIndexes(g model.Manifest) entityIndexes {
	sessionsByID := make(map[string]model.Session, len(g.Sessions))
	for _, s := range g.Sessions {
		sessionsByID[s.ID] = s
	}

	windowsByID := make(map[string]model.Window, len(g.Windows))
	for _, w := range g.Windows {
		windowsByID[w.ID] = w
	}

	panesByID := make(map[string]model.Pane, len(g.Panes))

	panesByWindow := make(map[string][]model.Pane, len(g.Windows))
	for _, p := range g.Panes {
		panesByID[p.ID] = p
		panesByWindow[p.Window] = append(panesByWindow[p.Window], p)
	}

	linksBySession := make(map[string][]model.Link, len(g.Sessions))

	windowLinks := make(map[string][]model.Link, len(g.Windows))
	for _, l := range g.Links {
		linksBySession[l.Session] = append(linksBySession[l.Session], l)
		windowLinks[l.Window] = append(windowLinks[l.Window], l)
	}

	for sID := range linksBySession {
		slices.SortFunc(linksBySession[sID], func(a, b model.Link) int {
			return a.Index - b.Index
		})
	}

	return entityIndexes{
		sessionsByID:   sessionsByID,
		windowsByID:    windowsByID,
		panesByID:      panesByID,
		panesByWindow:  panesByWindow,
		linksBySession: linksBySession,
		windowLinks:    windowLinks,
	}
}

func buildGroupRoles(g model.Manifest) groupRoles {
	leaderOf := make(map[string]string, len(g.Groups))
	isFollower := make(map[string]bool, len(g.Sessions))
	groupOf := make(map[string]string, len(g.Sessions))
	nameOf := make(map[string]model.Bytes, len(g.Groups))

	for _, grp := range g.Groups {
		nameOf[grp.ID] = cloneBytes(grp.Name)
		if len(grp.Members) > 0 {
			leader := grp.Members[0]

			leaderOf[grp.ID] = leader
			for _, m := range grp.Members {
				groupOf[m] = grp.ID
			}

			for _, f := range grp.Members[1:] {
				isFollower[f] = true
			}
		}
	}

	return groupRoles{
		leaderOf:   leaderOf,
		isFollower: isFollower,
		groupOf:    groupOf,
		nameOf:     nameOf,
	}
}

func findWindowOwner(
	links []model.Link,
	roles groupRoles,
	sessions []model.Session,
) (string, string) {
	for _, l := range links {
		if grpID := roles.groupOf[l.Session]; grpID != "" {
			return roles.leaderOf[grpID], grpID
		}
	}

	for _, s := range sessions {
		for _, l := range links {
			if l.Session == s.ID {
				return s.ID, ""
			}
		}
	}

	return "", ""
}

func assignWindowOwnership(g model.Manifest, roles groupRoles, idx entityIndexes) windowOwnership {
	ownerSession := make(map[string]string, len(g.Windows))
	ownerGroup := make(map[string]string, len(g.Windows))

	for _, w := range g.Windows {
		sessionID, groupID := findWindowOwner(idx.windowLinks[w.ID], roles, g.Sessions)
		ownerSession[w.ID] = sessionID
		ownerGroup[w.ID] = groupID
	}

	initialWindowOf := make(map[string]string, len(g.Sessions))
	initialWindowIndex := make(map[string]int, len(g.Sessions))

	for _, s := range g.Sessions {
		if roles.isFollower[s.ID] {
			continue
		}

		hasLast := sessionHasLastLink(idx.linksBySession[s.ID])

		for _, l := range idx.linksBySession[s.ID] {
			if ownerSession[l.Window] == s.ID {
				// Reusing an inactive slot-0 window when the session has no last window would
				// push slot 0 into tmux's last-window stack once select-window switches away.
				if l.Index == 0 && (l.Active || hasLast) {
					initialWindowOf[s.ID] = l.Window
					initialWindowIndex[s.ID] = l.Index
				}

				break
			}
		}
	}

	return windowOwnership{
		ownerSession:       ownerSession,
		ownerGroup:         ownerGroup,
		initialWindowOf:    initialWindowOf,
		initialWindowIndex: initialWindowIndex,
	}
}

func sessionHasLastLink(links []model.Link) bool {
	for _, l := range links {
		if l.Last {
			return true
		}
	}

	return false
}

func newStepRegistry(
	sessionCount int,
	windowCount int,
	paneCount int,
	linkCount int,
) *stepRegistry {
	return &stepRegistry{
		sessionStepID:        make(map[string]string, sessionCount),
		sessionReadyStepID:   make(map[string]string, sessionCount),
		windowStepID:         make(map[string]string, windowCount),
		paneStepID:           make(map[string]string, paneCount),
		handledLinks:         make(map[linkSlotKey]bool, linkCount),
		linkStepIDs:          make(map[string][]string, sessionCount),
		closeBootstrapStepID: make(map[string]string, sessionCount),
		windowFinalStepID:    make(map[string]string, windowCount),
	}
}

func newStepPlanner(g model.Manifest) *stepPlanner {
	idx := buildEntityIndexes(g)
	roles := buildGroupRoles(g)
	own := assignWindowOwnership(g, roles, idx)

	initPanes := make(map[string]string, len(g.Windows))
	splitsOf := make(map[string][]splitPlan, len(g.Windows))

	for _, w := range g.Windows {
		initPane, splits := decomposeLayout(w.Layout)
		initPanes[w.ID] = initPane
		splitsOf[w.ID] = splits
	}

	return &stepPlanner{
		graph:     g,
		idx:       idx,
		roles:     roles,
		own:       own,
		initPanes: initPanes,
		splitsOf:  splitsOf,
		reg:       newStepRegistry(len(g.Sessions), len(g.Windows), len(g.Panes), len(g.Links)),
	}
}

func (p *stepPlanner) placeInitialWindow(session string, window string, index int) Step {
	id := "place-initial-window:" + session
	step := &PlaceInitialWindowStep{
		stepBase:  newStep(id, []string{p.reg.sessionStepID[session]}),
		SessionID: session,
		WindowID:  window,
		Index:     index,
	}
	p.reg.sessionReadyStepID[session] = id

	return step
}

func (p *stepPlanner) planSplits(
	windowID string,
	splits []splitPlan,
	previousSplit string,
) []Step {
	steps := make([]Step, 0, len(splits))

	for _, split := range splits {
		pane := p.idx.panesByID[split.newPaneID]
		splitID := "split-pane:" + split.newPaneID
		targetStep := p.reg.paneStepID[split.targetPaneID]

		spStep := &SplitPaneStep{
			stepBase:      newStep(splitID, []string{targetStep, previousSplit}),
			PaneID:        split.newPaneID,
			WindowID:      windowID,
			TargetPaneID:  split.targetPaneID,
			Axis:          split.axis,
			Width:         pane.Width,
			Height:        pane.Height,
			SubtreeWidth:  split.subtreeWidth,
			SubtreeHeight: split.subtreeHeight,
			Directory:     cloneBytes(pane.Directory),
			Title:         cloneBytes(pane.Title),
			Options:       cloneOptions(pane.Options),
			Launch:        cloneLaunch(pane.Launch),
			Terminal:      cloneTerminal(pane.Terminal),
		}
		steps = append(steps, spStep)
		p.reg.paneStepID[split.newPaneID] = splitID
		previousSplit = splitID
	}

	return steps
}

func (p *stepPlanner) planNonFollowerInitialWindow(
	s model.Session,
	wInit model.Window,
	wIdx int,
	pInitID string,
	splits []splitPlan,
) []Step {
	stepID := "create-session:" + s.ID
	steps := make([]Step, 0, 2+len(splits))

	step := &CreateSessionStep{
		stepBase:             newStep(stepID, nil),
		SessionID:            s.ID,
		Name:                 cloneBytes(s.Name),
		Directory:            cloneBytes(s.Directory),
		Group:                p.roles.groupOf[s.ID],
		GroupName:            cloneBytes(p.roles.nameOf[p.roles.groupOf[s.ID]]),
		GroupLeaderSessionID: "",
		InitialWindowID:      wInit.ID,
		InitialWindowIndex:   wIdx,
		InitialPaneID:        pInitID,
		Width:                wInit.Width,
		Height:               wInit.Height,
		BootstrapWindow:      false,
		InitialWindowName:    cloneBytes(wInit.Name),
		Options:              cloneOptions(s.Options),
		Environment:          cloneVariables(s.Environment),
	}
	steps = append(steps, step)
	p.reg.sessionStepID[s.ID] = stepID
	placement := p.placeInitialWindow(s.ID, wInit.ID, wIdx)
	steps = append(steps, placement)
	p.reg.windowStepID[wInit.ID] = stepID
	p.reg.paneStepID[pInitID] = stepID
	p.reg.handledLinks[linkSlotKey{session: s.ID, window: wInit.ID, index: wIdx}] = true

	return append(steps, p.planSplits(wInit.ID, splits, placement.ID())...)
}

func (p *stepPlanner) planWindowCreation(
	s model.Session,
	w model.Window,
	pInitID string,
	splits []splitPlan,
) []Step {
	var (
		lowestIdx int
		found     bool
	)

	for _, l := range p.idx.linksBySession[s.ID] {
		if l.Window == w.ID {
			if !found || l.Index < lowestIdx {
				lowestIdx = l.Index
				found = true
			}
		}
	}

	winStepID := "create-window:" + w.ID
	steps := make([]Step, 0, 1+len(splits))

	cwStep := &CreateWindowStep{
		stepBase: newStep(
			winStepID,
			[]string{p.reg.sessionStepID[s.ID], p.reg.sessionReadyStepID[s.ID]},
		),
		WindowID:       w.ID,
		OwnerSessionID: s.ID,
		OwnerGroupID:   p.own.ownerGroup[w.ID],
		Index:          lowestIdx,
		Name:           cloneBytes(w.Name),
		InitialPaneID:  pInitID,
		Width:          w.Width,
		Height:         w.Height,
		Options:        cloneOptions(w.Options),
	}
	steps = append(steps, cwStep)

	p.reg.windowStepID[w.ID] = winStepID
	p.reg.paneStepID[pInitID] = winStepID
	p.reg.handledLinks[linkSlotKey{session: s.ID, window: w.ID, index: lowestIdx}] = true

	return append(steps, p.planSplits(w.ID, splits, winStepID)...)
}

func (p *stepPlanner) planNonFollowerSessions() []Step {
	steps := make([]Step, 0, len(p.graph.Sessions))

	ownedWindowsBySession := make(map[string][]model.Window, len(p.graph.Sessions))
	for _, w := range p.graph.Windows {
		owner := p.own.ownerSession[w.ID]
		if owner != "" {
			ownedWindowsBySession[owner] = append(ownedWindowsBySession[owner], w)
		}
	}

	for _, s := range p.graph.Sessions {
		if p.roles.isFollower[s.ID] {
			continue
		}

		wInitID := p.own.initialWindowOf[s.ID]
		if wInitID != "" {
			wInit := p.idx.windowsByID[wInitID]
			pInitID := p.initPanes[wInitID]
			wIdx := p.own.initialWindowIndex[s.ID]
			steps = append(steps, p.planNonFollowerInitialWindow(
				s, wInit, wIdx, pInitID, p.splitsOf[wInitID],
			)...)
		} else {
			stepID := "create-session:" + s.ID
			csStep := &CreateSessionStep{
				stepBase:             newStep(stepID, nil),
				SessionID:            s.ID,
				Name:                 cloneBytes(s.Name),
				Directory:            cloneBytes(s.Directory),
				Group:                p.roles.groupOf[s.ID],
				GroupName:            cloneBytes(p.roles.nameOf[p.roles.groupOf[s.ID]]),
				GroupLeaderSessionID: "",
				InitialWindowID:      "",
				InitialWindowName:    nil,
				InitialWindowIndex:   0,
				InitialPaneID:        "",
				Width:                0,
				Height:               0,
				BootstrapWindow:      true,
				Options:              cloneOptions(s.Options),
				Environment:          cloneVariables(s.Environment),
			}
			steps = append(steps, csStep)
			p.reg.sessionStepID[s.ID] = stepID
			steps = append(
				steps,
				p.placeInitialWindow(s.ID, "", freeBootstrapIndex(p.idx.linksBySession[s.ID])),
			)
		}

		var createdStepIDs []string

		for _, w := range ownedWindowsBySession[s.ID] {
			if w.ID == wInitID {
				continue
			}

			wSteps := p.planWindowCreation(s, w, p.initPanes[w.ID], p.splitsOf[w.ID])

			steps = append(steps, wSteps...)
			for _, st := range wSteps {
				createdStepIDs = append(createdStepIDs, st.ID())
			}
		}

		if wInitID == "" && len(createdStepIDs) > 0 {
			closeStepID := "close-bootstrap:" + s.ID

			slices.Sort(createdStepIDs)
			createdStepIDs = slices.Compact(createdStepIDs)

			cbStep := &CloseBootstrapWindowStep{
				stepBase:  newStep(closeStepID, createdStepIDs),
				SessionID: s.ID,
			}
			steps = append(steps, cbStep)
			p.reg.closeBootstrapStepID[s.ID] = closeStepID
		}
	}

	return steps
}

func (p *stepPlanner) followerDependencies(leader string) []string {
	deps := []string{p.reg.sessionStepID[leader], p.reg.sessionReadyStepID[leader]}
	if cb := p.reg.closeBootstrapStepID[leader]; cb != "" {
		deps = append(deps, cb)
	}

	for _, l := range p.idx.linksBySession[leader] {
		deps = append(deps, p.reg.windowStepID[l.Window])
		for _, pane := range p.idx.panesByWindow[l.Window] {
			if p.reg.paneStepID[pane.ID] != p.reg.windowStepID[l.Window] {
				deps = append(deps, p.reg.paneStepID[pane.ID])
			}
		}
	}

	slices.Sort(deps)

	return slices.Compact(deps)
}

func (p *stepPlanner) planGroupFollowers() []Step {
	var steps []Step

	for _, grp := range p.graph.Groups {
		leader := p.roles.leaderOf[grp.ID]
		deps := p.followerDependencies(leader)

		for _, follower := range grp.Members[1:] {
			stepID := "create-session:" + follower
			folStep := &CreateSessionStep{
				stepBase:             newStep(stepID, deps),
				SessionID:            follower,
				Name:                 cloneBytes(p.idx.sessionsByID[follower].Name),
				Directory:            cloneBytes(p.idx.sessionsByID[follower].Directory),
				Group:                grp.ID,
				GroupName:            cloneBytes(p.roles.nameOf[grp.ID]),
				GroupLeaderSessionID: leader,
				InitialWindowID:      "",
				InitialWindowName:    nil,
				InitialWindowIndex:   0,
				InitialPaneID:        "",
				Width:                0,
				Height:               0,
				BootstrapWindow:      false,
				Options:              cloneOptions(p.idx.sessionsByID[follower].Options),
				Environment:          cloneVariables(p.idx.sessionsByID[follower].Environment),
			}
			steps = append(steps, folStep)

			p.reg.sessionStepID[follower] = stepID

			p.reg.sessionReadyStepID[follower] = stepID
			for _, l := range p.idx.linksBySession[follower] {
				p.reg.handledLinks[linkSlotKey{
					session: follower,
					window:  l.Window,
					index:   l.Index,
				}] = true
			}
		}
	}

	return steps
}

func (p *stepPlanner) planSharedLinks() []Step {
	var steps []Step

	for _, s := range p.graph.Sessions {
		for _, l := range p.idx.linksBySession[s.ID] {
			key := linkSlotKey{session: s.ID, window: l.Window, index: l.Index}
			if p.reg.handledLinks[key] {
				continue
			}

			linkStepID := fmt.Sprintf("link-window:%s:%s:%d", s.ID, l.Window, l.Index)

			deps := []string{
				p.reg.sessionStepID[s.ID],
				p.reg.sessionReadyStepID[s.ID],
				p.reg.windowStepID[l.Window],
			}
			for _, pane := range p.idx.panesByWindow[l.Window] {
				if p.reg.paneStepID[pane.ID] != p.reg.windowStepID[l.Window] {
					deps = append(deps, p.reg.paneStepID[pane.ID])
				}
			}

			slices.Sort(deps)
			deps = slices.Compact(deps)

			lwStep := &LinkWindowStep{
				stepBase:  newStep(linkStepID, deps),
				SessionID: s.ID,
				WindowID:  l.Window,
				Index:     l.Index,
				Flags:     cloneBytes(l.Flags),
				Active:    l.Active,
				Last:      l.Last,
			}
			steps = append(steps, lwStep)

			p.reg.linkStepIDs[s.ID] = append(p.reg.linkStepIDs[s.ID], linkStepID)
			p.reg.handledLinks[key] = true
		}
	}

	for _, s := range p.graph.Sessions {
		if p.reg.closeBootstrapStepID[s.ID] == "" && p.own.initialWindowOf[s.ID] == "" &&
			!p.roles.isFollower[s.ID] {
			stepID := "close-bootstrap:" + s.ID
			deps := slices.Clone(p.reg.linkStepIDs[s.ID])
			slices.Sort(deps)
			deps = slices.Compact(deps)

			cbStep := &CloseBootstrapWindowStep{
				stepBase:  newStep(stepID, deps),
				SessionID: s.ID,
			}
			steps = append(steps, cbStep)
			p.reg.closeBootstrapStepID[s.ID] = stepID
		}
	}

	return steps
}

func (p *stepPlanner) planWindowFinalization() []Step {
	var steps []Step

	for _, w := range p.graph.Windows {
		layoutStepID := "apply-layout:" + w.ID

		deps := []string{p.reg.windowStepID[w.ID]}
		for _, pane := range p.idx.panesByWindow[w.ID] {
			if p.reg.paneStepID[pane.ID] != p.reg.windowStepID[w.ID] {
				deps = append(deps, p.reg.paneStepID[pane.ID])
			}
		}

		slices.Sort(deps)
		deps = slices.Compact(deps)

		alStep := &ApplyLayoutStep{
			stepBase: newStep(layoutStepID, deps),
			WindowID: w.ID,
			Layout:   cloneLayout(w.Layout),
			Width:    w.Width,
			Height:   w.Height,
		}
		steps = append(steps, alStep)
		currentWinStep := layoutStepID

		pInitID := firstLeaf(w.Layout)
		if pInitID != "" {
			titleStepID := fmt.Sprintf("set-pane-title:%s:%s", w.ID, pInitID)
			titleDeps := []string{currentWinStep, p.reg.paneStepID[pInitID]}
			slices.Sort(titleDeps)
			titleDeps = slices.Compact(titleDeps)

			sptStep := &SetPaneTitleStep{
				stepBase: newStep(titleStepID, titleDeps),
				WindowID: w.ID,
				PaneID:   pInitID,
				Title:    cloneBytes(p.idx.panesByID[pInitID].Title),
			}
			steps = append(steps, sptStep)
			currentWinStep = titleStepID
		}

		activePaneID, lastPaneID := selectedPanes(p.idx.panesByWindow[w.ID])

		if activePaneID != "" {
			paneStepID := fmt.Sprintf("select-pane:%s:%s", w.ID, activePaneID)
			spStep := &SelectPaneStep{
				stepBase:   newStep(paneStepID, []string{currentWinStep}),
				WindowID:   w.ID,
				PaneID:     activePaneID,
				LastPaneID: lastPaneID,
			}
			steps = append(steps, spStep)
			currentWinStep = paneStepID
		}

		if w.Zoomed && activePaneID != "" {
			zoomStepID := fmt.Sprintf("apply-zoom:%s:%s", w.ID, activePaneID)
			azStep := &ApplyZoomStep{
				stepBase: newStep(zoomStepID, []string{currentWinStep}),
				WindowID: w.ID,
				PaneID:   activePaneID,
			}
			steps = append(steps, azStep)
			currentWinStep = zoomStepID
		}

		p.reg.windowFinalStepID[w.ID] = currentWinStep
	}

	return steps
}

func (p *stepPlanner) sessionNavigationDependencies(s model.Session) []string {
	deps := []string{p.reg.sessionStepID[s.ID], p.reg.sessionReadyStepID[s.ID]}
	for _, l := range p.idx.linksBySession[s.ID] {
		deps = append(deps, p.reg.windowFinalStepID[l.Window])
	}

	deps = append(deps, p.reg.linkStepIDs[s.ID]...)
	if cb := p.reg.closeBootstrapStepID[s.ID]; cb != "" {
		deps = append(deps, cb)
	}

	if p.roles.isFollower[s.ID] {
		grpID := p.roles.groupOf[s.ID]

		leader := p.roles.leaderOf[grpID]

		deps = append(deps, p.reg.linkStepIDs[leader]...)
		if cb := p.reg.closeBootstrapStepID[leader]; cb != "" {
			deps = append(deps, cb)
		}
	}

	slices.Sort(deps)

	return slices.Compact(deps)
}

func (p *stepPlanner) planSessionFinalization() []Step {
	steps := make([]Step, 0, len(p.graph.Sessions))

	for _, s := range p.graph.Sessions {
		var activeLink, lastLink *model.Link

		for i := range p.idx.linksBySession[s.ID] {
			l := &p.idx.linksBySession[s.ID][i]
			if l.Active {
				activeLink = l
			}

			if l.Last {
				lastLink = l
			}
		}

		stepID := "select-window:" + s.ID

		deps := p.sessionNavigationDependencies(s)
		lastWinID := ""
		lastIdx := -1

		if lastLink != nil {
			lastWinID = lastLink.Window
			lastIdx = lastLink.Index
		}

		activeWinID := ""
		activeIdx := 0

		if activeLink != nil {
			activeWinID = activeLink.Window
			activeIdx = activeLink.Index
		}

		swStep := &SelectWindowStep{
			stepBase:       newStep(stepID, deps),
			SessionID:      s.ID,
			ActiveWindowID: activeWinID,
			ActiveIndex:    activeIdx,
			LastWindowID:   lastWinID,
			LastIndex:      lastIdx,
		}
		steps = append(steps, swStep)
	}

	return steps
}

func (p *stepPlanner) generate() ([]Step, PlanSummary) {
	steps := make([]Step, 0, len(p.graph.Sessions)+len(p.graph.Windows)+len(p.graph.Panes))
	steps = append(steps, p.planNonFollowerSessions()...)
	steps = append(steps, p.planGroupFollowers()...)
	steps = append(steps, p.planSharedLinks()...)
	steps = append(steps, p.planWindowFinalization()...)
	steps = append(steps, p.planSessionFinalization()...)

	sharedWindows := 0
	sharedPanes := 0

	for _, w := range p.graph.Windows {
		if len(p.idx.windowLinks[w.ID]) > 1 {
			sharedWindows++
			sharedPanes += len(p.idx.panesByWindow[w.ID])
		}
	}

	summary := PlanSummary{
		SessionCount:      len(p.graph.Sessions),
		GroupCount:        len(p.graph.Groups),
		WindowCount:       len(p.graph.Windows),
		PaneCount:         len(p.graph.Panes),
		LinkCount:         len(p.graph.Links),
		StepCount:         len(steps),
		SharedWindowCount: sharedWindows,
		SharedPaneCount:   sharedPanes,
	}

	return steps, summary
}

func freeBootstrapIndex(links []model.Link) int {
	used := make(map[int]bool, len(links))
	for _, link := range links {
		used[link.Index] = true
	}

	for index := 0; ; index++ {
		if !used[index] {
			return index
		}
	}
}

func selectedPanes(panes []model.Pane) (string, string) {
	var active, last string

	for _, pane := range panes {
		if pane.Active {
			active = pane.ID
		}

		if pane.Last {
			last = pane.ID
		}
	}

	return active, last
}

func generateSteps(g model.Manifest) ([]Step, PlanSummary) {
	return newStepPlanner(g).generate()
}
