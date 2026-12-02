package gitsync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

// maxProblems bounds the problems kept in the sync state.
const maxProblems = 100

// importTip turns the branch tip into a revision through the same checks
// as `bp desired push`, as the git-import service identity (operator
// rights). A change that needs an admin is held as a pending revision.
func (s *Syncer) importTip(ctx context.Context, v *side) error {
	files, err := s.Remote.Files(ctx, v.tip)
	var pe *desiredstore.ProblemsError
	if errors.As(err, &pe) {
		s.invalid(ctx, v, pe)
		return nil
	}
	if err != nil {
		return err
	}
	if v.head.ID != 0 && desiredstore.TreeDigest(files) == v.head.TreeDigest {
		v.st.LastCommit, v.st.LastRevision = v.tip, v.head.ID
		return nil
	}
	commits, err := s.Remote.FirstParents(ctx, v.tip, v.st.LastCommit, 21)
	if err != nil {
		return err
	}
	res, err := s.Revisions.Create(ctx, desiredstore.Write{
		Fleet: s.Cfg.Fleet, Parent: v.head.ID, Files: files, Message: importMessage(commits),
		Author: desiredstore.GitImportAuthor, Source: desiredstore.Source{Kind: "git", GitCommit: v.tip},
		Action: desiredstore.ActionImport, HoldForAdmin: true,
	})
	switch {
	case errors.As(err, &pe):
		s.invalid(ctx, v, pe)
		return nil
	case errors.Is(err, desiredstore.ErrConflict):
		return nil // the head moved meanwhile: the next tick sees both sides moved
	case errors.Is(err, desiredstore.ErrNoChange):
		v.st.LastCommit, v.st.LastRevision = v.tip, v.head.ID
		return nil
	case err != nil:
		return err
	}
	s.Metrics.imported(s.Cfg.Fleet)
	if res.Pending {
		v.st.State, v.st.Detail.Pending = desiredstore.SyncAwaitingAdmin, res.Revision.ID
		v.st.Detail.Message = fmt.Sprintf("commit %s sets or widens blueprint.io/approval: never (%s), which needs an admin: "+
			"review it with bp desired diff --fleet %s %d %d, then bp desired apply-pending --fleet %s %d (or reject-pending)",
			short(v.tip), strings.Join(res.NeverScopes, ", "), s.Cfg.Fleet, v.head.ID, res.Revision.ID, s.Cfg.Fleet, res.Revision.ID)
		s.logger().WarnContext(ctx, "desired-state Git import held for an admin", "fleet", s.Cfg.Fleet, "commit", v.tip, "revision", res.Revision.ID)
		return nil
	}
	v.st.LastCommit, v.st.LastRevision = v.tip, res.Revision.ID
	s.logger().InfoContext(ctx, "desired-state revision imported from Git", "fleet", s.Cfg.Fleet, "commit", v.tip, "revision", res.Revision.ID)
	return nil
}

// invalid records a commit that can't be imported; it isn't tried again,
// and the head stays where it was.
func (s *Syncer) invalid(ctx context.Context, v *side, pe *desiredstore.ProblemsError) {
	v.st.State, v.st.Detail.FailedCommit, v.st.Detail.Problems = desiredstore.SyncInvalid, v.tip, nil
	for _, p := range pe.Problems[:min(len(pe.Problems), maxProblems)] {
		v.st.Detail.Problems = append(v.st.Detail.Problems, desiredstore.SyncProblem{File: p.File, Line: p.Line, Col: p.Col, Path: p.Path.String(), Msg: p.Msg})
	}
	v.st.Detail.Message = fmt.Sprintf("commit %s can't be imported (%d problem(s)); push a fixed commit to the branch", short(v.tip), len(pe.Problems))
	s.Metrics.importFailed(s.Cfg.Fleet)
	s.logger().WarnContext(ctx, "desired-state Git import refused", "fleet", s.Cfg.Fleet, "commit", v.tip, "problems", len(pe.Problems))
}

// checkPending follows the revision held for an admin. It reports whether
// sync should wait.
func (s *Syncer) checkPending(ctx context.Context, v *side) (bool, error) {
	ps, err := s.Revisions.Pending(ctx, s.Cfg.Fleet, true)
	if err != nil {
		return false, err
	}
	var p *desiredstore.Pending
	for i := range ps {
		if ps[i].ID == v.st.Detail.Pending {
			p = &ps[i]
		}
	}
	v.st.Detail.Pending = 0
	switch {
	case p == nil, p.State == desiredstore.PendingSuperseded:
		return false, nil
	case p.State == desiredstore.PendingApplied:
		v.st.LastCommit, v.st.LastRevision = p.Source.GitCommit, p.ID
		return false, nil
	case p.State == desiredstore.PendingRejected:
		v.st.State, v.st.Detail.FailedCommit = desiredstore.SyncInvalid, p.Source.GitCommit
		v.st.Detail.Problems = []desiredstore.SyncProblem{{Msg: "rejected by " + p.DecidedBy}}
		return false, nil
	}
	moved := v.head.ID != p.Parent
	if v.tip == p.Source.GitCommit && !moved {
		v.st.Detail.Pending = p.ID
		return true, nil // still waiting for an admin
	}
	// Git moved on, or the head did: the held change is out of date.
	if _, err = s.Revisions.Decide(ctx, s.Cfg.Fleet, p.ID, desiredstore.Decision{Action: desiredstore.ActionSupersede, By: desiredstore.GitImportAuthor}); err != nil &&
		!errors.Is(err, desiredstore.ErrNotPending) {
		return false, err
	}
	return false, nil
}

// importMessage describes the imported commits, newest first: the tip's
// subject, up to 20 commits, and the tip's commit, author and committer.
// Commit text is untrusted: invalid UTF-8 and NUL are replaced, and the
// message fits the store's limit.
func importMessage(commits []Commit) string {
	tip := commits[0]
	subject, _, _ := strings.Cut(strings.TrimSpace(tip.Message), "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "Import from Git: %s\n\n", clean(subject, 200))
	for i, c := range commits {
		if i == 20 {
			b.WriteString("- and earlier commits\n")
			break
		}
		subj, _, _ := strings.Cut(strings.TrimSpace(c.Message), "\n")
		fmt.Fprintf(&b, "- %s %s (%s)\n", short(c.SHA), clean(subj, 100), clean(c.Author.Name, 60))
	}
	tail := fmt.Sprintf("\nGit-Commit: %s\nGit-Author: %s <%s>\nGit-Committer: %s <%s>\n", tip.SHA,
		clean(tip.Author.Name, 100), clean(tip.Author.Email, 100), clean(tip.Committer.Name, 100), clean(tip.Committer.Email, 100))
	body := b.String()
	if room := desiredstore.MaxMessage - len(tail); len(body) > room {
		body = truncate(body, room-4) + "...\n"
	}
	return body + tail
}

// clean makes untrusted text safe to store: valid UTF-8, no NUL or line
// breaks, at most n bytes.
func clean(s string, n int) string {
	s = strings.ToValidUTF8(s, "?")
	s = strings.Map(func(r rune) rune {
		if r == 0 || r == '\n' || r == '\r' {
			return ' '
		}
		return r
	}, s)
	return truncate(s, n)
}

// truncate cuts s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
