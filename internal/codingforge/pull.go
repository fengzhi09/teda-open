package codingforge

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type ref struct {
	Ref, SHA string
	RepoID   int64 `json:"repo_id"`
}
type pull struct {
	Number            int64
	Title, State      string
	User              user
	Head, Base        ref
	MergeBase         string `json:"merge_base"`
	Merged, Mergeable bool
	MergeSHA          string `json:"merge_commit_sha"`
	MergedBy          user   `json:"merged_by"`
}

func (c *Client) find(ctx context.Context, branch string) (pull, error) {
	for page := 1; page <= 100; page++ {
		var prs []pull
		if err := c.call(ctx, fmt.Sprintf("/pulls?state=all&limit=20&page=%d", page), nil, &prs); err != nil {
			return pull{}, err
		}
		for _, pr := range prs {
			if pr.Head.Ref == branch && pr.Head.RepoID == c.ID {
				var current pull
				// Gitea briefly clears mergeable while its worker checks a review.
				// Re-read the authoritative ref before presenting the merge action.
				for attempt := 0; ; attempt++ {
					if err := c.call(ctx, fmt.Sprintf("/pulls/%d", pr.Number), nil, &current); err != nil {
						return pull{}, err
					}
					if c.Role != "merger" || current.State != "open" || current.Mergeable || attempt >= 2 {
						break
					}
					select {
					case <-ctx.Done():
						return pull{}, ErrUnavailable
					case <-time.After(120 * time.Millisecond):
					}
				}
				if current.User.Login != c.Author || current.Base.RepoID != c.ID || current.Base.Ref != c.Base ||
					current.Head.RepoID != c.ID || current.Head.Ref != branch || !shaPattern.MatchString(current.Head.SHA) {
					return pull{}, ErrConflict
				}
				return current, nil
			}
		}
		if len(prs) == 0 {
			return pull{}, nil
		}
	}
	return pull{}, ErrUnavailable
}

type review struct {
	ID                         int64
	State, Body                string
	CommitID                   string `json:"commit_id"`
	User                       user
	Stale, Dismissed, Official bool
}

func (c *Client) review(ctx context.Context, s *State) error {
	for page := 1; page <= 100; page++ {
		var reviews []review
		if err := c.call(ctx, fmt.Sprintf("/pulls/%d/reviews?limit=20&page=%d", s.Number, page), nil, &reviews); err != nil {
			return err
		}
		for _, r := range reviews {
			if r.ID <= s.ReviewID || r.Dismissed || r.Stale || !r.Official || r.CommitID != s.HeadSHA || r.User.Login != c.Reviewer {
				continue
			}
			switch r.State {
			case "APPROVED":
				s.Status = "approved"
			case "REQUEST_CHANGES":
				s.Status = "changes_requested"
			default:
				continue
			}
			s.ReviewID, s.Reviewer, s.Comment = r.ID, r.User.Login, r.Body
		}
		if len(reviews) == 0 {
			return nil
		}
	}
	return ErrUnavailable
}

func (c *Client) Read(ctx context.Context, v Candidate) (State, error) {
	return c.scoped().read(ctx, v)
}
func (c *Client) read(ctx context.Context, v Candidate) (State, error) {
	s, _, err := c.inspect(ctx, v)
	if err != nil {
		return State{}, err
	}
	return s, nil
}

func (c *Client) inspect(ctx context.Context, v Candidate) (State, []edit, error) {
	branch, err := c.branch(v)
	if err != nil {
		return State{}, nil, err
	}
	if err := c.authenticate(ctx); err != nil {
		return State{}, nil, err
	}
	var base struct {
		Commit    struct{ ID string }
		Protected bool
		Approvals int  `json:"required_approvals"`
		CanMerge  bool `json:"user_can_merge"`
	}
	if err := c.call(ctx, "/branches/"+c.Base, nil, &base); err != nil {
		return State{}, nil, err
	}
	if !base.Protected || base.Approvals != 1 || base.CanMerge != (c.Role == "merger") {
		return State{}, nil, ErrDenied
	}
	pr, err := c.find(ctx, branch)
	if err != nil {
		return State{}, nil, err
	}
	s := State{
		Repository: c.Repository, BaseBranch: c.Base, HeadBranch: branch, BaseSHA: base.Commit.ID,
		Actor: c.actor(), Role: c.Role, Author: c.Author, Title: v.Title, Actions: []string{},
	}
	if pr.Number == 0 {
		edits, err := c.changes(ctx, v, s)
		s.Status = "ready"
		if c.Role == "author" {
			s.Actions = []string{"create"}
		}
		return s, edits, err
	}
	s.Number, s.HeadSHA, s.BaseSHA, s.Title = pr.Number, pr.Head.SHA, pr.MergeBase, pr.Title
	s.URL = fmt.Sprintf("%s/%s/pulls/%d", c.url, c.Repository, s.Number)
	s.Status = "open"
	if err := c.review(ctx, &s); err != nil {
		return State{}, nil, err
	}
	if _, err := c.changes(ctx, v, s); err != nil {
		if err == ErrConflict && !pr.Merged {
			s.Status = "stale"
			return s, nil, nil
		}
		return State{}, nil, err
	}
	switch {
	case pr.Merged:
		if pr.MergedBy.Login != c.Merger || s.Status != "approved" {
			return State{}, nil, ErrConflict
		}
		s.MergeSHA, s.Status = pr.MergeSHA, "merged"
		if err := c.verifyMerge(ctx, s); err != nil {
			return State{}, nil, err
		}
	case pr.State != "open":
		s.Status = "closed"
	case s.BaseSHA != base.Commit.ID || pr.Base.SHA != s.BaseSHA:
		s.Status = "stale"
	case c.Role == "reviewer":
		if s.Status != "approved" {
			s.Actions = append(s.Actions, "approve")
		}
		if s.Status != "changes_requested" {
			s.Actions = append(s.Actions, "request_changes")
		}
	case c.Role == "merger" && s.Status == "approved" && pr.Mergeable:
		s.Actions = []string{"merge"}
	}
	return s, nil, nil
}

// Enforce Gitea's own stale-base and independent-approval checks as well as
// the adapter's preflight. Gitea's merge endpoint only accepts a head CAS.
func (c *Client) merge(ctx context.Context, s State) error {
	var rule struct {
		BlockAdmin      bool     `json:"block_admin_merge_override"`
		BlockOutdated   bool     `json:"block_on_outdated_branch"`
		BlockRejected   bool     `json:"block_on_rejected_reviews"`
		RestrictReviews bool     `json:"enable_approvals_whitelist"`
		Reviewers       []string `json:"approvals_whitelist_username"`
		Teams           []string `json:"approvals_whitelist_teams"`
		Dismiss         bool     `json:"dismiss_stale_approvals"`
		AllowPush       bool     `json:"enable_push"`
		RestrictMerges  bool     `json:"enable_merge_whitelist"`
		Mergers         []string `json:"merge_whitelist_usernames"`
		MergeTeams      []string `json:"merge_whitelist_teams"`
	}
	if err := c.call(ctx, "/branch_protections/"+c.Base, nil, &rule); err != nil {
		return err
	}
	if rule.AllowPush || !rule.BlockAdmin || !rule.BlockOutdated || !rule.BlockRejected || !rule.Dismiss ||
		!rule.RestrictReviews || len(rule.Reviewers) != 1 || rule.Reviewers[0] != c.Reviewer || len(rule.Teams) != 0 ||
		!rule.RestrictMerges || len(rule.Mergers) != 1 || rule.Mergers[0] != c.Merger || len(rule.MergeTeams) != 0 {
		return ErrDenied
	}
	return c.call(ctx, fmt.Sprintf("/pulls/%d/merge", s.Number), map[string]string{"do": "merge", "head_commit_id": s.HeadSHA}, nil)
}

func (c *Client) create(ctx context.Context, v Candidate, s State, edits []edit) error {
	title := strings.TrimSpace(s.Title)
	if title == "" || len(title) > 1000 {
		return ErrInvalid
	}
	// One new-branch commit, with no checkout and no execution of repository code.
	data := map[string]any{"branch": s.BaseBranch, "new_branch": s.HeadBranch, "message": title, "files": edits}
	err := c.call(ctx, "/contents", data, nil)
	// If a previous reply was lost, reuse the branch only after proving its
	// exact author, base, full contents and absence of unrelated changes.
	if err != nil && err != ErrConflict {
		return err
	}
	var head struct{ Commit struct{ ID string } }
	if err := c.call(ctx, "/branches/"+s.HeadBranch, nil, &head); err != nil {
		return err
	}
	s.HeadSHA = head.Commit.ID
	if _, err := c.changes(ctx, v, s); err != nil {
		return err
	}
	return c.call(ctx, "/pulls", map[string]string{"base": s.BaseBranch, "head": s.HeadBranch, "title": title}, nil)
}
