package knowledge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"teda/internal/session"
)

const RetryExperienceCatalogEnv = "TEDA_RETRY_EXPERIENCE_CATALOG"

type CodingRetryTarget struct {
	TaskID           string              `json:"task_id"`
	WorkspaceID      string              `json:"workspace_id"`
	WorkspaceRef     string              `json:"workspace_ref"`
	PrimaryWorkspace bool                `json:"-"`
	GoalID           string              `json:"goal_id"`
	GoalSpecRevision uint64              `json:"goal_spec_revision"`
	VerifierDigest   string              `json:"-"`
	Dimensions       map[string][]string `json:"dimensions"`
}

type RetryMethod struct {
	EvidenceRef     string
	Revision        int
	Digest          string
	Text            string
	BindingRevision int
}

type CodingRetryCatalog struct {
	service    *Service
	path       string
	credential [32]byte
	purpose    string
}

func NewCodingRetryCatalog(path, token, purpose string) (*CodingRetryCatalog, error) {
	if !filepath.IsAbs(path) || !tokenShapeOK(token) || purpose == "" {
		return nil, errors.New("重试经验需要绝对的私有目录路径及已配置的知识凭据")
	}
	service, err := NewService(NewStore(path))
	if err != nil {
		return nil, err
	}
	return &CodingRetryCatalog{service: service, path: path, credential: credentialDigest(token), purpose: purpose}, nil
}

func (c *CodingRetryCatalog) Resolve(ctx context.Context, target CodingRetryTarget) ([]RetryMethod, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	info, err := os.Lstat(c.path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, false, errors.New("无法读取私有重试经验目录")
	}
	state, err := c.service.Current()
	if err != nil {
		return nil, false, errors.New("重试经验目录无法校验")
	}
	id, err := c.service.resolveCredential(state, c.credential)
	if err != nil {
		return nil, false, nil
	}
	auth, binding, err := c.service.authorize(state, id, target.TaskID, c.purpose)
	scope := map[string]string{"goal_id": target.GoalID, "workspace_id": target.WorkspaceID}
	if _, bound := binding.ObjectScope["workspace_ref"]; bound || !target.PrimaryWorkspace {
		if target.WorkspaceRef == "" || binding.ObjectScope["workspace_ref"] != target.WorkspaceRef {
			return nil, false, nil
		}
		scope["workspace_ref"] = target.WorkspaceRef
	}
	if err != nil || target.WorkspaceID == "" || target.GoalID == "" || binding.ObjectScope["goal_id"] != target.GoalID ||
		binding.ObjectScope["workspace_id"] != target.WorkspaceID ||
		(binding.GoalSpecRevision != 0 && binding.GoalSpecRevision != target.GoalSpecRevision) || !taskContextMatches(binding.ContextDimensions, target.Dimensions) {
		return nil, false, nil
	}
	var methods []RetryMethod
	refs := slices.Clone(binding.VisibleEvidenceRefs)
	slices.Sort(refs)
	now := c.service.now()
	for _, ref := range refs {
		e, ok := state.Entry(ref)
		if !ok || !e.IsExperience() || e.ExperienceConditions == nil || e.ExperienceReview == nil ||
			!e.ExperienceReview.valid(e.OriginTaskID) || e.ExperienceReview.VerifierDigest != target.VerifierDigest ||
			e.FactStatus != "current" || e.Lifecycle != "present" || !timeValid(e, now) ||
			!entryVerified(e) || !entryAllowed(e, auth, binding, c.purpose, scope) {
			continue
		}
		if len(e.Text) > 3000 || Digest([]byte(e.Text)) != e.Source.SpanDigest ||
			session.Redact(e.Text) != e.Text || session.SafeText(e.Text) != e.Text {
			return nil, false, errors.New("已登记经验的正文未通过复用校验")
		}
		methods = append(methods, RetryMethod{EvidenceRef: e.EvidenceRef, Revision: e.Revision, Digest: e.Source.SpanDigest, Text: e.Text, BindingRevision: binding.BindingRevision})
		if len(methods) == 3 {
			break
		}
	}
	if digest, err := c.service.Store().FileDigest(); err != nil || digest != state.Digest {
		return nil, false, errors.New("读取时重试经验目录已变更")
	}
	return methods, true, ctx.Err()
}
