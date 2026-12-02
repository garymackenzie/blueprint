package gitsync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

// Winners of a conflict.
const (
	WinnerBlueprint = "blueprint"
	WinnerGit       = "git"
)

// Errors from Resolve.
var (
	ErrNotConflict = errors.New("this fleet's Git sync is not stopped on a conflict")
	ErrWinner      = errors.New(`winner must be "blueprint" or "git"`)
	ErrBusy        = errors.New("another replica is syncing this fleet; try again")
)

// Resolve ends a conflict as an admin decided (ADR-0023):
//
//   - "blueprint": a commit with the head's files goes on top of the
//     branch, so Git's history is kept and its content replaced;
//   - "git": the branch tip is imported on top of the head, with the
//     resolving admin as its author, so the never rule is satisfied; it
//     must still pass validation.
//
// Nothing is merged or forced. The caller holds the fleet's lock.
func (s *Syncer) Resolve(ctx context.Context, winner string, by desiredstore.Author) (desiredstore.GitSync, error) {
	if winner != WinnerBlueprint && winner != WinnerGit {
		return desiredstore.GitSync{}, ErrWinner
	}
	st, err := s.States.Get(ctx, s.Cfg.Fleet)
	if err != nil {
		return st, err
	}
	if st.State != desiredstore.SyncConflict {
		return st, ErrNotConflict
	}
	tip, err := s.Remote.Tip(ctx)
	if err != nil {
		return st, err
	}
	head, err := s.Revisions.Head(ctx, s.Cfg.Fleet)
	if err != nil && !errors.Is(err, desiredstore.ErrNotFound) {
		return st, fmt.Errorf("reading the head: %w", err)
	}
	var commit string
	var rev desiredstore.ID
	if winner == WinnerBlueprint {
		commit, rev, err = s.blueprintWins(ctx, tip, head.Meta, by)
	} else {
		commit, rev, err = s.gitWins(ctx, tip, head.Meta, by)
	}
	if err != nil {
		return st, err
	}
	st = desiredstore.GitSync{
		Fleet: s.Cfg.Fleet, LastCommit: commit, LastRevision: rev, State: desiredstore.SyncOK,
		Detail: desiredstore.GitSyncDetail{GitTip: commit, Head: rev, Resolved: &desiredstore.GitSyncResolve{Winner: winner, By: by.Name, At: time.Now().UTC()}},
	}
	s.logger().InfoContext(ctx, "desired-state Git conflict resolved", "fleet", s.Cfg.Fleet, "winner", winner, "by", by.Name, "commit", commit, "revision", rev)
	s.Metrics.observe(st)
	return st, s.States.Put(ctx, st)
}

func (s *Syncer) blueprintWins(ctx context.Context, tip string, head desiredstore.Meta, by desiredstore.Author) (string, desiredstore.ID, error) {
	if head.ID == 0 {
		return "", 0, errors.New("the fleet has no revision to put in Git")
	}
	files, err := s.Revisions.Files(ctx, s.Cfg.Fleet, head.ID)
	if err != nil {
		return "", 0, fmt.Errorf("reading revision %d: %w", head.ID, err)
	}
	c := exportCommit(s.Cfg.Fleet, head)
	c.Message = fmt.Sprintf("Blueprint wins: revision %d replaces the branch (resolved by %s)\n\n%s", head.ID, by.Name, c.Message)
	c.When = time.Now().UTC()
	sha, err := s.Remote.Push(ctx, tip, files, c)
	if errors.Is(err, ErrRemoteMoved) {
		return "", 0, fmt.Errorf("%w meanwhile; try again", err)
	}
	if err != nil {
		return "", 0, err
	}
	if err = s.Revisions.Note(ctx, desiredstore.AuditEntry{
		Fleet: s.Cfg.Fleet, Action: desiredstore.ActionResolveGit, From: head.ID, To: head.ID,
		ChangedBy: by.Name, TokenID: by.TokenID,
	}); err != nil {
		return "", 0, err
	}
	return sha, head.ID, nil
}

func (s *Syncer) gitWins(ctx context.Context, tip string, head desiredstore.Meta, by desiredstore.Author) (string, desiredstore.ID, error) {
	if tip == "" {
		return "", 0, errors.New("the branch is empty: nothing to import")
	}
	files, err := s.Remote.Files(ctx, tip)
	if err != nil {
		return "", 0, err
	}
	commits, err := s.Remote.FirstParents(ctx, tip, "", 21)
	if err != nil {
		return "", 0, err
	}
	res, err := s.Revisions.Create(ctx, desiredstore.Write{
		Fleet: s.Cfg.Fleet, Parent: head.ID, Files: files, Message: importMessage(commits),
		Author: by, Admin: true, Source: desiredstore.Source{Kind: "git", GitCommit: tip}, Action: desiredstore.ActionResolveGit,
	})
	if errors.Is(err, desiredstore.ErrNoChange) {
		return tip, head.ID, nil
	}
	if err != nil {
		return "", 0, err
	}
	return tip, res.Revision.ID, nil
}

// Resolve resolves the fleet's conflict under its lock, waiting briefly
// for a tick in progress on another replica.
func (r *Runner) Resolve(ctx context.Context, fleet, winner string, by desiredstore.Author) (desiredstore.GitSync, error) {
	s := r.syncers[fleet]
	if s == nil {
		return desiredstore.GitSync{}, ErrNotConfigured
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		unlock, ok, err := r.locker.Lock(ctx, fleet)
		if err != nil {
			return desiredstore.GitSync{}, err
		}
		if ok {
			defer unlock()
			return s.Resolve(ctx, winner, by)
		}
		if time.Now().After(deadline) {
			return desiredstore.GitSync{}, ErrBusy
		}
		select {
		case <-ctx.Done():
			return desiredstore.GitSync{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// ErrNotConfigured means the fleet doesn't sync with Git.
var ErrNotConfigured = errors.New("this fleet has no Git sync configured")
