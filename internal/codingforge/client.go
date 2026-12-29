package codingforge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

type Client struct {
	url, token, repoPath string
	binding              `json:"-"`
	blobs                map[string]string
	trees                map[string]tree
}

// Cache only content-addressed objects in one request. A later operation
// authenticates again and rereads branch protection, refs, PR and reviews.
func (c Client) scoped() *Client {
	c.blobs = make(map[string]string)
	c.trees = make(map[string]tree)
	return &c
}

type binding struct {
	Repository  string `json:"repository"`
	ID          int64  `json:"repository_id"`
	WorkspaceID string `json:"workspace_id"`
	GoalID      string `json:"goal_id"`
	Base        string `json:"base_branch"`
	Role        string `json:"role"`
	Author      string `json:"author"`
	Reviewer    string `json:"reviewer"`
	Merger      string `json:"merger"`
}

var namePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,99}$`)
var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Open only accepts a backend-owned configuration path. A web request cannot
// pick a repository, endpoint, role or credential.
func Open(workspaceID string) (*Client, error) {
	path := os.Getenv("TEDA_CODING_FORGE")
	if path == "" {
		return nil, ErrUnconfigured
	}
	// Go FileMode on Windows does not describe the file's ACL.
	if runtime.GOOS == "windows" {
		return nil, ErrInvalid
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0022 != 0 {
		return nil, ErrInvalid
	}
	fi, err := os.Lstat(path)
	if err != nil || !filepath.IsAbs(path) || !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 || fi.Size() > 16384 {
		return nil, ErrInvalid
	}
	var conf struct {
		binding
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrInvalid
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(fi, actual) || actual.Mode().Perm()&0077 != 0 {
		return nil, ErrInvalid
	}
	b, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil || len(b) > 16384 || json.Unmarshal(b, &conf) != nil {
		return nil, ErrInvalid
	}
	if workspaceID == "" || conf.WorkspaceID != workspaceID {
		return nil, ErrUnconfigured
	}
	u, err := url.Parse(conf.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || conf.URL != "http://127.0.0.1:"+u.Port() ||
		conf.ID < 1 || conf.GoalID == "" || !shaPattern.MatchString(conf.Token) {
		return nil, ErrInvalid
	}
	owner, name, ok := strings.Cut(conf.Repository, "/")
	if !ok {
		return nil, ErrInvalid
	}
	for _, field := range []string{owner, name, conf.Author, conf.Reviewer, conf.Merger, conf.Base} {
		if !namePattern.MatchString(field) {
			return nil, ErrInvalid
		}
	}
	c := &Client{binding: conf.binding, url: conf.URL, token: conf.Token, repoPath: "/repos/" + conf.Repository}
	if c.actor() == "" || strings.EqualFold(c.Author, c.Reviewer) || strings.EqualFold(c.Author, c.Merger) || strings.EqualFold(c.Reviewer, c.Merger) {
		return nil, ErrInvalid
	}
	return c, nil
}

func (c *Client) actor() string {
	return map[string]string{"author": c.Author, "reviewer": c.Reviewer, "merger": c.Merger}[c.Role]
}

// A dedicated transport keeps host proxy settings out of authenticated traffic.
var localHTTP = &http.Client{
	Timeout:       8 * time.Second,
	Transport:     &http.Transport{MaxIdleConns: 8, IdleConnTimeout: 30 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c *Client) call(ctx context.Context, route string, data, out any) error {
	method := "GET"
	var body io.Reader
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return ErrInvalid
		}
		method = "POST"
		body = bytes.NewReader(b)
	}
	if route != "/user" {
		route = c.repoPath + route
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+"/api/v1"+route, body)
	if err != nil {
		return ErrInvalid
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := localHTTP.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 401, 403, 404:
		return ErrDenied
	case 409, 412, 422:
		return ErrConflict
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return ErrUnavailable
	}
	if out != nil && json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out) != nil {
		return ErrUnavailable
	}
	return nil
}

type user struct{ Login string }

func (c *Client) authenticate(ctx context.Context) error {
	var me user
	if err := c.call(ctx, "/user", nil, &me); err != nil {
		return err
	}
	if me.Login != c.actor() {
		return ErrDenied
	}
	var repo struct {
		ID          int64
		Name        string `json:"full_name"`
		Private     bool
		Permissions struct{ Push bool }
	}
	if err := c.call(ctx, "", nil, &repo); err != nil {
		return err
	}
	if !repo.Private || repo.ID != c.ID || repo.Name != c.Repository || !repo.Permissions.Push {
		return ErrDenied
	}
	return nil
}
