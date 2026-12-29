package codingforge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"maps"
	"slices"
	"strings"
)

func digest(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// Derive the branch from the verified revision. A changed title or an
// advanced base must not create a second PR for an existing delivery.
func (c *Client) branch(v Candidate) (string, error) {
	if v.GoalID != c.GoalID {
		return "", ErrDenied
	}
	if v.Baseline == nil || len(v.Baseline) > 512 || v.TaskID == "" || v.RunID == "" || v.CandidateID == "" ||
		v.PatchDigest == "" || v.VerifierDigest == "" || len(v.Files) == 0 || len(v.Files) > 100 {
		return "", ErrInvalid
	}
	v.Title = ""
	v.Files = slices.Clone(v.Files)
	slices.SortFunc(v.Files, func(a, b File) int { return cmp.Compare(a.Path, b.Path) })
	var total int
	for i, f := range v.Files {
		total += len(f.Data)
		if total > 4<<20 || !fs.ValidPath(f.Path) || f.Path == "." || strings.ContainsAny(f.Path, "\\\x00\r\n") || len(f.Path) > 1024 || f.Executable ||
			(i > 0 && v.Files[i-1].Path == f.Path) || (f.Delete && (len(f.Data) != 0 || f.BeforeSHA256 == "")) {
			return "", ErrInvalid
		}
		for _, part := range strings.Split(f.Path, "/") {
			switch strings.ToLower(part) {
			case ".git", ".gitea", ".github", ".forgejo", ".gitmodules", ".teda":
				return "", ErrDenied
			}
		}
	}
	raw, _ := json.Marshal(struct {
		Workspace string
		Delivery  Candidate
	}{c.WorkspaceID, v})
	return "teda-" + digest(raw)[:32], nil
}

type object struct{ Path, Mode, SHA string }
type tree map[string]object

func (c *Client) tree(ctx context.Context, sha string) (tree, error) {
	if !shaPattern.MatchString(sha) {
		return nil, ErrConflict
	}
	if entries, ok := c.trees[sha]; ok {
		return maps.Clone(entries), nil
	}
	var r struct {
		Tree      []object
		Truncated bool
		Total     int `json:"total_count"`
	}
	if err := c.call(ctx, "/git/trees/"+sha+"?recursive=true", nil, &r); err != nil {
		return nil, err
	}
	if r.Truncated || r.Total != len(r.Tree) {
		return nil, ErrUnavailable
	}
	files := make(tree, len(r.Tree))
	for _, o := range r.Tree {
		if o.Mode != "040000" {
			files[o.Path] = o
		}
	}
	c.trees[sha] = maps.Clone(files)
	return files, nil
}
func (c *Client) matches(ctx context.Context, o object, want string) error {
	if o.Mode != "100644" || !shaPattern.MatchString(o.SHA) {
		return ErrConflict
	}
	if hash, ok := c.blobs[o.SHA]; ok {
		if hash != want {
			return ErrConflict
		}
		return nil
	}
	var blob struct{ Content []byte }
	if err := c.call(ctx, "/git/blobs/"+o.SHA, nil, &blob); err != nil {
		return err
	}
	c.blobs[o.SHA] = digest(blob.Content)
	if c.blobs[o.SHA] != want {
		return ErrConflict
	}
	return nil
}

type edit struct {
	Path      string `json:"path"`
	Operation string `json:"operation"`
	SHA       string `json:"sha,omitempty"`
	Content   string `json:"content"`
}

// Check before-images on the exact base and compare the whole candidate
// tree, including unchanged blobs and modes. Ignore no extra head changes.
func (c *Client) changes(ctx context.Context, v Candidate, s State) ([]edit, error) {
	old, err := c.tree(ctx, s.BaseSHA)
	if err != nil {
		return nil, err
	}
	if len(old) != len(v.Baseline) {
		return nil, ErrConflict
	}
	for path, sha := range v.Baseline {
		if err := c.matches(ctx, old[path], strings.TrimPrefix(sha, "sha256:")); err != nil {
			return nil, err
		}
	}
	var next tree
	if s.HeadSHA != "" {
		if err := c.parents(ctx, s.HeadSHA, c.Author, s.BaseSHA); err != nil {
			return nil, err
		}
		next, err = c.tree(ctx, s.HeadSHA)
		if err != nil {
			return nil, err
		}
	}
	edits := make([]edit, 0, len(v.Files))
	for _, f := range v.Files {
		before, exists := old[f.Path]
		op := edit{Path: f.Path, Operation: "create", Content: base64.StdEncoding.EncodeToString(f.Data)}
		if exists != (f.BeforeSHA256 != "") {
			return nil, ErrConflict
		}
		if exists {
			if strings.TrimPrefix(f.BeforeSHA256, "sha256:") != strings.TrimPrefix(v.Baseline[f.Path], "sha256:") {
				return nil, ErrConflict
			}
			op.Operation, op.SHA = "update", before.SHA
			if f.Delete {
				op.Operation = "delete"
			}
		}
		edits = append(edits, op)
		if next != nil {
			if f.Delete {
				delete(old, f.Path)
				continue
			}
			if err := c.matches(ctx, next[f.Path], digest(f.Data)); err != nil {
				return nil, err
			}
			old[f.Path] = next[f.Path]
		}
	}
	if next != nil && !maps.Equal(old, next) {
		return nil, ErrConflict
	}
	return edits, nil
}

func (c *Client) parents(ctx context.Context, sha, author string, parents ...string) error {
	if !shaPattern.MatchString(sha) {
		return ErrConflict
	}
	var commit struct {
		Author  user
		Parents []struct{ SHA string }
	}
	if err := c.call(ctx, "/git/commits/"+sha, nil, &commit); err != nil {
		return err
	}
	if commit.Author.Login != author || len(commit.Parents) != len(parents) {
		return ErrConflict
	}
	for i, p := range parents {
		if commit.Parents[i].SHA != p {
			return ErrConflict
		}
	}
	return nil
}

func (c *Client) verifyMerge(ctx context.Context, s State) error {
	if err := c.parents(ctx, s.MergeSHA, c.Merger, s.BaseSHA, s.HeadSHA); err != nil {
		return err
	}
	merged, err := c.tree(ctx, s.MergeSHA)
	if err != nil {
		return err
	}
	head, err := c.tree(ctx, s.HeadSHA)
	if err != nil {
		return err
	}
	if !maps.Equal(merged, head) {
		return ErrConflict
	}
	return nil
}
