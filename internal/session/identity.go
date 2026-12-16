package session

import (
	"errors"
	"unicode/utf8"
)

var ErrInvalidIdentity = errors.New("invalid session identity")

// HistoryIdentity names a session in switch, remote switch and agent view history. Entries match
// only when every field is equal, so a session on another tmux socket, in another snapshot
// repository or behind another connection keeps separate history, while a live session keeps its
// history across tmux server restarts.
type HistoryIdentity struct {
	Origin           string `json:"origin"`
	ConnectionID     string `json:"connectionId"`
	Socket           string `json:"socket"`
	RepositorySource string `json:"repositorySource"`
	Name             string `json:"name"`
}

// ShortcutIdentity names a session for its picker shortcut key. It leaves out the tmux socket and
// snapshot repository, which differ between the live and saved forms of one session, so a key
// follows a session between them.
type ShortcutIdentity struct {
	Origin       string
	ConnectionID string
	Name         string
}

func (i HistoryIdentity) ShortcutIdentity() ShortcutIdentity {
	return ShortcutIdentity{Origin: i.Origin, ConnectionID: i.ConnectionID, Name: i.Name}
}

func (i HistoryIdentity) Validate() error {
	if i.Name == "" {
		return ErrInvalidIdentity
	}

	if !utf8.ValidString(i.Name) ||
		!utf8.ValidString(i.Origin) ||
		!utf8.ValidString(i.ConnectionID) ||
		!utf8.ValidString(i.Socket) ||
		!utf8.ValidString(i.RepositorySource) {
		return ErrInvalidIdentity
	}

	return nil
}

func validateShortcutIdentity(identity ShortcutIdentity) error {
	if identity.Name == "" ||
		!utf8.ValidString(identity.Name) ||
		!utf8.ValidString(identity.Origin) ||
		!utf8.ValidString(identity.ConnectionID) {
		return ErrInvalidIdentity
	}

	return nil
}
