package feedback

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
)

const HostConfigEnv = "TEDA_FEEDBACK_CONFIG"

var ErrDisabled = errors.New("feedback: host configuration is disabled")

// HostIdentity comes from the trusted runtime's authenticated project binding.
type HostIdentity struct {
	WorkspaceID, ProjectID, ProjectRoot string
	ReadRoots                           []string
	PermissionScope, ScorerVersion      string
}

type HostLabels struct {
	BSPID       string `json:"bsp_id"`
	BSPRevision string `json:"bsp_revision"`
	Industry    string `json:"industry"`
	Profession  string `json:"profession"`
}

type HostBinding struct {
	Scope
	Collect, Read bool
	Labels        []HostLabels
}

type hostRegistration struct {
	ID              string       `json:"id"`
	WorkspaceID     string       `json:"workspace_id"`
	ProjectID       string       `json:"project_id"`
	ProjectRoot     string       `json:"project_root"`
	ReadRoots       []string     `json:"read_roots"`
	PermissionScope string       `json:"permission_scope"`
	ScorerVersion   string       `json:"scorer_version"`
	Collect         bool         `json:"collect"`
	Read            bool         `json:"read"`
	Labels          []HostLabels `json:"labels"`
}

func (r hostRegistration) binding() HostBinding {
	return HostBinding{
		Scope:   Scope{r.WorkspaceID, r.ProjectID, r.PermissionScope, r.ScorerVersion},
		Collect: r.Collect, Read: r.Read, Labels: r.Labels,
	}
}

// LookupHost returns the current grant and labels for a trusted project.
func LookupHost(ctx context.Context, identity HostIdentity) (HostBinding, error) {
	reg, _, err := findHost(ctx, os.Getenv(HostConfigEnv), identity, "")
	if err != nil {
		return HostBinding{}, err
	}
	if !reg.Collect && !reg.Read {
		return HostBinding{}, ErrDenied
	}
	return reg.binding(), nil
}

// RecordHost records host-produced structured facts when feedback is configured.
// Report errors separately from the business result.
func RecordHost(ctx context.Context, identity HostIdentity, facts ...Fact) error {
	path := os.Getenv(HostConfigEnv)
	if path == "" {
		return nil
	}
	reg, _, err := findHost(ctx, path, identity, "")
	if err != nil {
		return err
	}
	if !reg.Collect {
		return ErrDenied
	}
	for _, f := range facts {
		if !reg.allowsFact(f) {
			return ErrDenied
		}
	}
	store, err := openGrant(ctx, path, identity, reg, Write)
	if err != nil {
		return err
	}
	defer store.Close()
	return store.Record(ctx, facts...)
}

// PageHost reads receipts for a trusted project.
func PageHost(ctx context.Context, identity HostIdentity, after int64, limit int) ([]Receipt, error) {
	path := os.Getenv(HostConfigEnv)
	reg, _, err := findHost(ctx, path, identity, "")
	if err != nil {
		return nil, err
	}
	store, err := openGrant(ctx, path, identity, reg, Read)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	return store.Page(ctx, after, limit)
}

func (r hostRegistration) allowsFact(f Fact) bool {
	allowed := func(h Handling) bool {
		labels := HostLabels{h.BSPID, h.BSPRevision, h.Industry, h.Profession}
		return slices.Contains(r.Labels, labels)
	}
	if f.Handling != nil && !allowed(*f.Handling) {
		return false
	}
	if t := f.Transfer; t != nil {
		if !allowed(t.Receiver) || (t.LocalOffer != nil && t.LocalOffer.PermissionScope != r.PermissionScope) {
			return false
		}
	}
	if d := f.Delegation; d != nil {
		return slices.Contains(r.Labels, HostLabels{d.BSPID, d.BSPRevision, d.Industry, d.Profession})
	}
	return true
}

func openGrant(ctx context.Context, path string, identity HostIdentity, reg hostRegistration, action Action) (*Store, error) {
	authorize := func(ctx context.Context, _ Scope, requested Action) error {
		if requested != action || os.Getenv(HostConfigEnv) != path {
			return ErrDenied
		}
		current, _, err := findHost(ctx, path, identity, reg.ID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(reg, current) {
			return ErrDenied
		}
		if action == Write && current.Collect || action == Read && current.Read {
			return nil
		}
		return ErrDenied
	}
	scope := reg.binding().Scope
	if err := authorize(ctx, scope, action); err != nil {
		return nil, err
	}
	// A dedicated digest keeps paths opaque and separates grants without request-controlled file names.
	// Access changes require a new permission_scope when a grant is reissued.
	dir := filepath.Join(filepath.Dir(path), "feedback-"+grantKey(path, reg))
	if action == Write {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, ErrInvalid
		}
	}
	if action == Read {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotReady
		}
	}
	if err := privateDirectory(dir); err != nil {
		return nil, err
	}
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		info, err := os.Lstat(filepath.Join(dir, "feedback.sqlite"+suffix))
		if errors.Is(err, os.ErrNotExist) {
			if action == Read && suffix == "" {
				return nil, ErrNotReady
			}
			continue
		}
		if err != nil || !info.Mode().IsRegular() || !exclusiveOwner(info) {
			return nil, ErrInvalid
		}
	}
	store, err := Open(ctx, Config{PrivateDir: dir, Scope: scope, Authorize: authorize})
	if err != nil && !errors.Is(err, ErrDenied) {
		return nil, ErrInvalid
	}
	return store, err
}

func grantKey(path string, reg hostRegistration) string {
	reg.Collect, reg.Read = false, false
	binding, _ := json.Marshal(reg)
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte(path+"\x00"), binding...)))
}
