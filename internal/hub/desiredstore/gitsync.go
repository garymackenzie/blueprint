package desiredstore

import "time"

// Git sync states (ADR-0023).
const (
	SyncOK            = "ok"
	SyncConflict      = "conflict"
	SyncAwaitingAdmin = "awaiting-admin"
	SyncInvalid       = "invalid"
	SyncError         = "error"
)

// GitSync is a fleet's Git sync state: the commit and revision last known
// to match, and why sync stopped, if it did. It lives here, with the other
// desired-state records, so storage needs no Git code.
type GitSync struct {
	Fleet string `json:"fleet"`
	// LastCommit and LastRevision are the Git commit and revision known
	// to hold the same files ("" and 0 before the first sync).
	LastCommit   string        `json:"last_commit,omitempty"`
	LastRevision ID            `json:"last_revision,omitempty"`
	State        string        `json:"state"`
	Detail       GitSyncDetail `json:"detail"`
	Updated      time.Time     `json:"updated,omitzero"`
}

// GitSyncDetail explains the state.
type GitSyncDetail struct {
	// GitTip and Head are what the last check saw on each side.
	GitTip string `json:"git_tip,omitempty"`
	Head   ID     `json:"head,omitempty"`
	// Error is the last failure to reach or update the repository.
	Error string `json:"error,omitempty"`
	// FailedCommit is a commit that couldn't be imported, with its
	// problems; it isn't tried again.
	FailedCommit string          `json:"failed_commit,omitempty"`
	Problems     []SyncProblem   `json:"problems,omitempty"`
	Pending      ID              `json:"pending,omitempty"` // held for an admin
	Message      string          `json:"message,omitempty"` // for people
	Resolved     *GitSyncResolve `json:"resolved,omitempty"`
}

// SyncProblem is one validation problem in an imported commit.
type SyncProblem struct {
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
	Col  int    `json:"col,omitempty"`
	Path string `json:"path,omitempty"`
	Msg  string `json:"msg"`
}

// GitSyncResolve records how an admin last resolved a conflict.
type GitSyncResolve struct {
	Winner string    `json:"winner"` // "blueprint" or "git"
	By     string    `json:"by"`
	At     time.Time `json:"at"`
}
