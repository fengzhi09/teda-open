package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type grantView func(context.Context, string, os.FileInfo, []hostRegistration) (map[string]bool, error)

func findHost(ctx context.Context, path string, identity HostIdentity, id string) (hostRegistration, []string, error) {
	return resolveHost(ctx, path, identity, id, observeGrants)
}

func resolveHost(ctx context.Context, path string, identity HostIdentity, id string, view grantView) (hostRegistration, []string, error) {
	if err := ctx.Err(); err != nil {
		return hostRegistration{}, nil, err
	}
	if path == "" {
		return hostRegistration{}, nil, ErrDisabled
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || privateDirectory(filepath.Dir(path)) != nil {
		return hostRegistration{}, nil, ErrInvalid
	}
	roots := append([]string(nil), identity.ReadRoots...)
	if identity.ProjectRoot != "" {
		roots = append(roots, identity.ProjectRoot)
	}
	if !validHostRoots(path, roots) {
		return hostRegistration{}, nil, ErrInvalid
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := view(ctx, path, nil, nil); err != nil {
			return hostRegistration{}, nil, err
		}
		return hostRegistration{}, nil, ErrDenied
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || !exclusiveOwner(info) {
		return hostRegistration{}, nil, ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return hostRegistration{}, nil, ErrInvalid
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() > 1<<20 {
		return hostRegistration{}, nil, ErrInvalid
	}
	var cfg struct {
		Registrations []hostRegistration `json:"registrations"`
	}
	dec := json.NewDecoder(io.LimitReader(f, 1<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return hostRegistration{}, nil, ErrInvalid
	}

	var selected hostRegistration
	ids := make(map[string]bool)
	projects := make(map[[3]string]bool)
	for _, r := range cfg.Registrations {
		key := [3]string{r.WorkspaceID, r.ProjectID, r.ProjectRoot}
		if !tokens(r.ID, r.WorkspaceID, r.ProjectID, r.PermissionScope, r.ScorerVersion) || ids[r.ID] || projects[key] || len(r.Labels) == 0 {
			return hostRegistration{}, nil, ErrInvalid
		}
		ids[r.ID], projects[key] = true, true
		for _, l := range r.Labels {
			if !tokens(l.BSPID, l.BSPRevision, l.Industry, l.Profession) {
				return hostRegistration{}, nil, ErrInvalid
			}
		}
		roots = append(roots, r.ProjectRoot)
		roots = append(roots, r.ReadRoots...)
		if id != "" {
			if id == r.ID {
				selected = r
			}
		} else if key == [3]string{identity.WorkspaceID, identity.ProjectID, identity.ProjectRoot} {
			selected = r
		}
	}
	if !validHostRoots(path, roots) {
		return hostRegistration{}, nil, ErrInvalid
	}
	active, err := view(ctx, path, opened, cfg.Registrations)
	if err != nil {
		return hostRegistration{}, nil, err
	}
	if selected.ID == "" || (identity.ProjectRoot != "" &&
		(selected.WorkspaceID != identity.WorkspaceID || selected.ProjectID != identity.ProjectID || selected.ProjectRoot != identity.ProjectRoot)) ||
		(identity.PermissionScope != "" && identity.PermissionScope != selected.PermissionScope) ||
		(identity.ScorerVersion != "" && identity.ScorerVersion != selected.ScorerVersion) {
		return hostRegistration{}, nil, ErrDenied
	}
	key := grantKey(path, selected)
	selected.Collect = active[key+string(Write)]
	selected.Read = active[key+string(Read)]
	return selected, roots, nil
}

func validHostRoots(path string, roots []string) bool {
	for _, root := range roots {
		if !canonicalDirectory(root) || pathsOverlap(filepath.Dir(path), root) {
			return false
		}
	}
	return true
}

func canonicalDirectory(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || path != real {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func privateDirectory(path string) error {
	if !canonicalDirectory(path) {
		return ErrInvalid
	}
	info, err := os.Stat(path)
	if err != nil || !ownedByHost(info) || info.Mode().Perm() != 0700 {
		return ErrInvalid
	}
	return trustedAncestors(path)
}

func trustedAncestors(path string) error {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || !info.IsDir() {
			return ErrInvalid
		}
		if !trustedOwner(info) ||
			(info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0) {
			return ErrInvalid
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

func pathsOverlap(a, b string) bool {
	return containsPath(a, b) || containsPath(b, a)
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return true
	}
	// Case-insensitive file systems may resolve distinct spellings to the same directory.
	ancestor, err := os.Stat(parent)
	if err != nil {
		return false
	}
	for current := child; ; current = filepath.Dir(current) {
		if info, err := os.Stat(current); err == nil && os.SameFile(ancestor, info) {
			return true
		}
		if filepath.Dir(current) == current {
			return false
		}
	}
}

func absentDirectory(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ErrInvalid
	}
	parent := filepath.Dir(path)
	if !canonicalDirectory(parent) || trustedAncestors(parent) != nil {
		return ErrInvalid
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return ErrDenied
	}
	return nil
}

// ValidateHostPrivateDirectory limits host files to the feedback configuration directory or a private child.
func ValidateHostPrivateDirectory(path string, identity HostIdentity) error {
	roots := append([]string{identity.ProjectRoot}, identity.ReadRoots...)
	config := os.Getenv(HostConfigEnv)
	if !filepath.IsAbs(config) || !containsPath(filepath.Dir(config), path) ||
		privateDirectory(path) != nil || !validHostRoots(filepath.Join(path, "binding"), roots) {
		return ErrInvalid
	}
	return nil
}
