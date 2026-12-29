package knowledge

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func BindCodingExperienceTask(ctx context.Context, path, subject, purpose, recipient, tokenEnv string, target CodingRetryTarget) error {
	if !filepath.IsAbs(path) || !textLen(subject, 1, 128) || !textLen(purpose, 1, 64) ||
		!textLen(recipient, 1, 128) || !envName.MatchString(tokenEnv) || !tokenShapeOK(os.Getenv(tokenEnv)) ||
		target.TaskID == "" || target.GoalID == "" || target.GoalSpecRevision == 0 || target.WorkspaceID == "" || target.WorkspaceRef == "" ||
		len(target.Dimensions) == 0 || !validateContextDimensions(target.Dimensions) {
		return errors.New("需要当前工程任务、确认维度、主体、用途及本机知识读取凭据")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	initial := Catalog{SchemaVersion: SchemaVersion, ReleaseRef: "private_experience", Entries: []Entry{}}
	scope := map[string]string{"goal_id": target.GoalID, "workspace_id": target.WorkspaceID, "workspace_ref": target.WorkspaceRef}
	return updateExperienceCatalog(ctx, path, &initial, func(c *Catalog) (bool, error) {
		return bindCodingExperience(c, subject, purpose, recipient, tokenEnv, target, scope)
	})
}

func bindCodingExperience(c *Catalog, subject, purpose, recipient, tokenEnv string, target CodingRetryTarget, scope map[string]string) (bool, error) {
	changed := false
	bi := slices.IndexFunc(c.TaskBindings, func(b TaskBinding) bool { return b.TaskID == target.TaskID })
	if bi < 0 {
		c.TaskBindings = append(c.TaskBindings, TaskBinding{
			TaskID: target.TaskID, RequirementID: target.GoalID, BindingRevision: 1, GoalSpecRevision: target.GoalSpecRevision,
			ObjectScope: scope, ContextDimensions: target.Dimensions, AllowedPurposes: []string{purpose},
		})
		changed = true
	} else {
		b := &c.TaskBindings[bi]
		if b.GoalSpecRevision != target.GoalSpecRevision || !maps.Equal(b.ObjectScope, scope) ||
			!taskContextMatches(b.ContextDimensions, target.Dimensions) || !slices.Contains(b.AllowedPurposes, purpose) {
			return false, errors.New("任务在目录中已有不同的工程、目标、标签或用途绑定")
		}
	}
	if slices.ContainsFunc(c.Authorizations, func(a Authorization) bool {
		return a.SubjectID != subject && slices.Contains(a.TaskIDs, target.TaskID)
	}) {
		return false, errors.New("该任务已绑定到另一私有经验主体")
	}
	ai := slices.IndexFunc(c.Authorizations, func(a Authorization) bool { return a.SubjectID == subject })
	if ai < 0 {
		c.Authorizations = append(c.Authorizations, Authorization{
			SubjectID: subject, RecipientProfile: recipient, TokenEnv: tokenEnv, Purposes: []string{purpose}, TaskIDs: []string{target.TaskID},
		})
		return true, nil
	}
	a := &c.Authorizations[ai]
	if a.TokenEnv != tokenEnv || a.RecipientProfile != recipient || !slices.Contains(a.Purposes, purpose) {
		return false, errors.New("主体在目录中已有不同的凭据、接收端或用途，拒绝扩大原授权")
	}
	if !slices.Contains(a.TaskIDs, target.TaskID) {
		if !slices.Equal(a.Purposes, []string{purpose}) {
			return false, errors.New("本次登记只允许明确给出的一个用途")
		}
		a.TaskIDs = append(a.TaskIDs, target.TaskID)
		changed = true
	}
	return changed, nil
}
