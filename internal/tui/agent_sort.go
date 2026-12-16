package tui

import (
	"cmp"
	"slices"
	"strings"

	"github.com/zigai/sesh/internal/session"
)

const (
	agentSortPosition  agentSort = "position"
	agentSortName      agentSort = "name"
	agentSortAttention agentSort = "attention"
	agentSortRecent    agentSort = "recent"
)

const (
	rankWaiting = 0
	rankFailed  = 1
	rankIdle    = 2
	rankRunning = 3
	rankUnknown = 4
)

const (
	recentRankAttention = 0
	recentRankIdle      = 1
	recentRankRunning   = 2
	recentRankUnknown   = 3
)

type agentSort string

func parseAgentSort(value string) agentSort {
	switch agentSort(strings.ToLower(strings.TrimSpace(value))) {
	case agentSortName:
		return agentSortName
	case agentSortAttention:
		return agentSortAttention
	case agentSortRecent:
		return agentSortRecent
	case agentSortPosition:
		return agentSortPosition
	default:
		return agentSortPosition
	}
}

func (order agentSort) label() string {
	switch order {
	case agentSortName:
		return "name"
	case agentSortAttention:
		return "attention"
	case agentSortRecent:
		return "recent"
	case agentSortPosition:
		return "position"
	default:
		return "position"
	}
}

func sortAgentSessions(agents []session.AgentSession, order agentSort) {
	slices.SortStableFunc(agents, func(left session.AgentSession, right session.AgentSession) int {
		return compareAgentsForSort(left, right, order)
	})
}

func compareAgentsForSort(
	left session.AgentSession,
	right session.AgentSession,
	order agentSort,
) int {
	switch order {
	case agentSortName:
		return compareAgentSessions(left, right)
	case agentSortAttention:
		if diff := compareAgentAttention(left, right); diff != 0 {
			return diff
		}
	case agentSortRecent:
		if diff := compareAgentRecent(left, right); diff != 0 {
			return diff
		}
	case agentSortPosition:
	}

	if position := compareAgentPositions(left, right); position != 0 {
		return position
	}

	return compareAgentSessions(left, right)
}

func compareAgentAttention(left session.AgentSession, right session.AgentSession) int {
	if priority := cmp.Compare(
		agentAttentionRank(left.Status),
		agentAttentionRank(right.Status),
	); priority != 0 {
		return priority
	}

	if agentAttentionRank(left.Status) <= rankIdle {
		return compareAgentStatusSince(left, right)
	}

	return 0
}

func compareAgentRecent(left session.AgentSession, right session.AgentSession) int {
	if bucket := cmp.Compare(
		agentRecentRank(left.Status),
		agentRecentRank(right.Status),
	); bucket != 0 {
		return bucket
	}

	return compareAgentStatusSinceDesc(left, right)
}

func compareAgentPositions(left session.AgentSession, right session.AgentSession) int {
	if left.PositionKnown != right.PositionKnown {
		if left.PositionKnown {
			return -1
		}

		return 1
	}

	if !left.PositionKnown {
		return 0
	}

	for _, coordinates := range [][2]int{
		{left.WindowIndex, right.WindowIndex},
		{left.PaneLeft, right.PaneLeft},
		{left.PaneTop, right.PaneTop},
	} {
		if position := cmp.Compare(coordinates[0], coordinates[1]); position != 0 {
			return position
		}
	}

	return 0
}

func agentAttentionRank(status session.AgentStatus) int {
	switch status.DisplayStatus() {
	case session.AgentStatusWaiting:
		return rankWaiting
	case session.AgentStatusFailed:
		return rankFailed
	case session.AgentStatusIdle, session.AgentStatusInterrupted:
		return rankIdle
	case session.AgentStatusRunning:
		return rankRunning
	case session.AgentStatusUnknown,
		session.AgentStatusSleeping,
		session.AgentStatusMerged,
		session.AgentStatusClosed:
		return rankUnknown
	default:
		return rankUnknown
	}
}

func compareAgentStatusSince(left session.AgentSession, right session.AgentSession) int {
	if left.StatusSince.IsZero() != right.StatusSince.IsZero() {
		if left.StatusSince.IsZero() {
			return 1
		}

		return -1
	}

	return left.StatusSince.Compare(right.StatusSince)
}

func agentRecentRank(status session.AgentStatus) int {
	switch status.DisplayStatus() {
	case session.AgentStatusWaiting, session.AgentStatusFailed:
		return recentRankAttention
	case session.AgentStatusIdle, session.AgentStatusInterrupted:
		return recentRankIdle
	case session.AgentStatusRunning:
		return recentRankRunning
	case session.AgentStatusUnknown,
		session.AgentStatusSleeping,
		session.AgentStatusMerged,
		session.AgentStatusClosed:
		return recentRankUnknown
	default:
		return recentRankUnknown
	}
}

func compareAgentStatusSinceDesc(left session.AgentSession, right session.AgentSession) int {
	if left.StatusSince.IsZero() != right.StatusSince.IsZero() {
		if left.StatusSince.IsZero() {
			return 1
		}

		return -1
	}

	return right.StatusSince.Compare(left.StatusSince)
}

func (m *Model) setAgentSort(order agentSort) {
	selected := m.selectedSessionIdentity()
	m.listViewportPolicy = listViewportFollowSelection
	m.listTop = 0
	m.agentSort = order
	m.refreshDisplaySessions()
	m.filterSessions()
	m.restoreSelectedSession(selected)
}
