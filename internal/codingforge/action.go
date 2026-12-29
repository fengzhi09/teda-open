package codingforge

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

func (c *Client) Apply(ctx context.Context, v Candidate, a Action) (State, error) {
	if a.CommandID == "" || len(a.Comment) > 1024 || !utf8.ValidString(a.Comment) {
		return State{}, ErrInvalid
	}
	c = c.scoped()
	s, edits, err := c.inspect(ctx, v)
	if err != nil {
		return State{}, err
	}
	if s.BaseSHA != a.BaseSHA || s.HeadSHA != a.HeadSHA || s.Number != a.Number || s.ReviewID != a.ReviewID {
		return State{}, ErrConflict
	}
	if !slices.Contains(s.Actions, a.Kind) {
		return State{}, ErrDenied
	}
	switch a.Kind {
	case "create":
		err = c.create(ctx, v, s, edits)
	case "approve", "request_changes":
		if a.Kind == "request_changes" && strings.TrimSpace(a.Comment) == "" {
			return State{}, ErrInvalid
		}
		event := map[string]string{"approve": "APPROVED", "request_changes": "REQUEST_CHANGES"}[a.Kind]
		err = c.call(ctx, fmt.Sprintf("/pulls/%d/reviews", s.Number), map[string]string{"event": event, "commit_id": s.HeadSHA, "body": a.Comment}, nil)
	case "merge":
		err = c.merge(ctx, s)
	default:
		return State{}, ErrDenied
	}
	if err != nil {
		return State{}, err
	}
	next, err := c.read(ctx, v)
	if err != nil {
		return State{}, err
	}
	expected := map[string]string{"create": "open", "approve": "approved", "request_changes": "changes_requested", "merge": "merged"}
	// Gitea recomputes mergeability after a write. Retry a read, never the write.
	for i := 0; i < 3 && next.Status != expected[a.Kind]; i++ {
		select {
		case <-ctx.Done():
			return State{}, ErrUnavailable
		case <-time.After(time.Duration(i+1) * 100 * time.Millisecond):
		}
		next, err = c.read(ctx, v)
		if err != nil {
			return State{}, err
		}
	}
	if next.Status != expected[a.Kind] || next.BaseSHA != s.BaseSHA || (s.Number != 0 && (next.Number != s.Number || next.HeadSHA != s.HeadSHA)) {
		return State{}, ErrConflict
	}
	if a.Kind == "merge" {
		var base struct{ Commit struct{ ID string } }
		if err := c.call(ctx, "/branches/"+c.Base, nil, &base); err != nil {
			return State{}, err
		}
		if base.Commit.ID != next.MergeSHA {
			return State{}, ErrConflict
		}
	}
	return next, nil
}
