package tui

import "github.com/zigai/sesh/internal/session"

const (
	// ExitActionNone leaves nothing for the host: the picker was canceled, or the selection already
	// finished inside the model.
	ExitActionNone ExitAction = iota
	// ExitActionSwitchSession switches the invoking client to the local Target and, when PaneID is set,
	// selects that pane.
	ExitActionSwitchSession
	// ExitActionAttachLocal attaches the picker's terminal to the local Target, used when the picker runs
	// outside tmux and has no client to switch.
	ExitActionAttachLocal
	// ExitActionAttachRemote runs the attach to the remote Target in the picker's terminal, focusing PaneID
	// when set.
	ExitActionAttachRemote
	// ExitActionDetachOrigin detaches the invoking client so control returns to the origin host that
	// opened this picker over the origin bridge.
	ExitActionDetachOrigin
	// ExitActionReplayKey sends Key to the popup's client after the popup closes.
	ExitActionReplayKey
	// ExitActionOpenTaskProject opens the task picker for the project directory Project.
	ExitActionOpenTaskProject
)

// ExitAction names the follow-up the host runs after the picker program exits.
type ExitAction uint8

// Result is the single follow-up a picker leaves for its host once the program has exited.
// Action decides which payload fields are set; the others are zero.
type Result struct {
	Action ExitAction
	// Target is the session for SwitchSession, AttachLocal and AttachRemote.
	//exhaustruct:optional
	Target session.Session
	// PaneID is the pane to focus for SwitchSession and AttachRemote; empty keeps the active one.
	//exhaustruct:optional
	PaneID string
	// Key is the tmux key for ReplayKey.
	//exhaustruct:optional
	Key string
	// Project is the project directory for OpenTaskProject.
	//exhaustruct:optional
	Project string
}

// Result reports what the host must do after the program exits. It is meaningful only once the
// program has exited without error.
func (m *Model) Result() Result {
	return m.result
}
