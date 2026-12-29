package knowledge

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"teda/internal/filelock"
)

// ExperienceConditions are verified against the target task's registered context
// on both search and fetch. Unknown exclusion dimensions make a release ineligible.
type ExperienceConditions struct {
	Applicable map[string][]string `json:"applicable"`
	Excluded   map[string][]string `json:"excluded"`
}

func (c ExperienceConditions) Allows(tags map[string][]string) bool {
	if !c.valid() {
		return false
	}
	for dim, values := range c.Applicable {
		if !slices.ContainsFunc(tags[dim], func(tag string) bool { return slices.Contains(values, tag) }) {
			return false
		}
	}
	for dim, values := range c.Excluded {
		actual := tags[dim]
		if len(actual) == 0 || slices.ContainsFunc(actual, func(tag string) bool { return slices.Contains(values, tag) }) {
			return false
		}
	}
	return true
}

func (c ExperienceConditions) Excludes(tags map[string][]string) bool {
	for dim, values := range c.Excluded {
		if slices.ContainsFunc(tags[dim], func(tag string) bool { return slices.Contains(values, tag) }) {
			return true
		}
	}
	return false
}

func (c ExperienceConditions) valid() bool {
	return len(c.Applicable) > 0 && len(c.Excluded) > 0 && validateContextDimensions(c.Applicable) && validateContextDimensions(c.Excluded)
}

func validateContextDimensions(dims map[string][]string) bool {
	if len(dims) > 7 {
		return false
	}
	for dim, tags := range dims {
		if !textLen(dim, 1, 64) || len(tags) == 0 || len(tags) > 16 {
			return false
		}
		for _, tag := range tags {
			if !textLen(tag, 1, 128) || strings.TrimSpace(tag) != tag {
				return false
			}
		}
	}
	return true
}

// ExperienceReview retains identities and digests only. The independently
// verified tasks and the reviewer's approval remain pinned to the proposal.
type ExperienceReview struct {
	ProposalDigest string `json:"proposal_digest"`
	Reviewer       string `json:"reviewer"`
	SourceDigest   string `json:"source_digest"`
	PositiveDigest string `json:"positive_digest"`
	NegativeDigest string `json:"negative_digest"`
	PositiveTask   string `json:"positive_task"`
	NegativeTask   string `json:"negative_task"`
	VerifierDigest string `json:"verifier_digest"`
	ReviewedAt     string `json:"reviewed_at"`
}

func (r ExperienceReview) valid(origin string) bool {
	return digestPattern.MatchString(r.ProposalDigest) && digestPattern.MatchString(r.SourceDigest) &&
		digestPattern.MatchString(r.PositiveDigest) && digestPattern.MatchString(r.NegativeDigest) &&
		r.PositiveTask != "" && r.NegativeTask != "" && r.PositiveTask != origin && r.NegativeTask != origin &&
		r.PositiveTask != r.NegativeTask && r.VerifierDigest != "" && r.Reviewer != "" && r.ReviewedAt != ""
}

// ReleaseExperience installs one explicitly reviewed, private entry. The existing
// task binding and subject must already authorize the recipient and purpose.
func ReleaseExperience(ctx context.Context, path, subject, purpose string, entry Entry) error {
	return editExperienceCatalog(ctx, path, func(c *Catalog) (bool, error) {
		if entry.ExperienceConditions == nil || entry.ExperienceReview == nil || !entry.ExperienceReview.valid(entry.OriginTaskID) ||
			entry.FactStatus != "current" || entry.Lifecycle != "present" || !entry.IsExperience() ||
			!entryVerified(entry) || len(entry.AllowedTaskIDs) != 0 || len(entry.ExperienceTargetGoals) != 0 {
			return false, errors.New("缺少已核对的经验及独立样本审核")
		}
		if prior := slices.IndexFunc(c.Entries, func(e Entry) bool { return e.EvidenceRef == entry.EvidenceRef }); prior >= 0 {
			e := c.Entries[prior]
			if e.FactStatus == "current" && e.ExperienceReview != nil &&
				e.ExperienceReview.ProposalDigest == entry.ExperienceReview.ProposalDigest &&
				e.ExperienceReview.PositiveDigest == entry.ExperienceReview.PositiveDigest &&
				e.ExperienceReview.NegativeDigest == entry.ExperienceReview.NegativeDigest &&
				e.ExperienceReview.Reviewer == entry.ExperienceReview.Reviewer && e.ExperiencePurpose == purpose && slices.Equal(e.AllowedSubjects, []string{subject}) {
				return false, nil
			}
			return false, errors.New("经验引用已存在或已撤回")
		}
		auth, binding, err := experienceDeliveryTarget(c, entry.OriginTaskID, subject, purpose)
		if err != nil {
			return false, err
		}
		if !entry.ExperienceConditions.Allows(binding.ContextDimensions) ||
			!taskContextMatches(binding.ContextDimensions, entry.Tags) || entry.ObjectScope["goal_id"] != binding.ObjectScope["goal_id"] {
			return false, errors.New("源任务的登记标签或对象范围与审核结果不一致")
		}
		entry.ObjectScope = maps.Clone(binding.ObjectScope)
		entry.ExperiencePurpose = purpose
		entry.AllowedSubjects = []string{auth.SubjectID}
		entry.AllowedRecipients = []string{auth.RecipientProfile}
		c.Entries = append(c.Entries, entry)
		addExperienceVisibility(binding, entry.EvidenceRef)
		return true, nil
	})
}

// ExperienceReuseTarget carries the scope confirmed by the target task's
// authorized goalbook reader. Same-goal grants do not need additional confirmation.
type ExperienceReuseTarget struct {
	GoalID     string
	Dimensions map[string][]string
}

func GrantExperience(ctx context.Context, path, ref, task, subject, purpose string, target *ExperienceReuseTarget) error {
	_, err := GrantExperienceWithReceipt(ctx, path, ref, task, subject, purpose, target)
	return err
}

func GrantExperienceWithReceipt(ctx context.Context, path, ref, task, subject, purpose string, target *ExperienceReuseTarget) (ExperienceAccessReceipt, error) {
	var receipt ExperienceAccessReceipt
	err := editExperienceCatalog(ctx, path, func(c *Catalog) (bool, error) {
		entry, err := releasedExperience(c, ref)
		if err != nil {
			return false, err
		}
		if entry.FactStatus != "current" || entry.Lifecycle != "present" {
			return false, errors.New("经验已撤回")
		}
		auth, binding, err := experienceDeliveryTarget(c, task, subject, purpose)
		if err != nil {
			return false, err
		}
		if entry.ExperiencePurpose != purpose || !entry.ExperienceConditions.Allows(binding.ContextDimensions) ||
			!slices.Contains(entry.AllowedSubjects, auth.SubjectID) || !slices.Contains(entry.AllowedRecipients, auth.RecipientProfile) {
			return false, errors.New("目标任务超出经验审核的标签或接收范围")
		}
		scope := maps.Clone(entry.ObjectScope)
		targetGoal := binding.ObjectScope["goal_id"]
		if target != nil && (target.GoalID != targetGoal || !taskContextMatches(binding.ContextDimensions, target.Dimensions)) {
			return false, errors.New("已确认的目标和标签与目录授权不一致")
		}
		crossGoal := scope["goal_id"] != targetGoal
		if crossGoal {
			if target == nil || task == entry.OriginTaskID {
				return false, errors.New("跨目标复用需要另行确认目标与已核对的标签")
			}
			scope["goal_id"] = targetGoal
		}
		if !maps.Equal(scope, binding.ObjectScope) {
			return false, errors.New("目标任务的其他对象范围与原经验不同")
		}
		previousGoal := entry.ExperienceTargetGoals[task]
		if previousGoal != "" && previousGoal != targetGoal {
			return false, errors.New("该任务已有不同目标的固定经验授权")
		}
		changed := false
		if crossGoal && previousGoal == "" {
			if entry.ExperienceTargetGoals == nil {
				entry.ExperienceTargetGoals = make(map[string]string)
			}
			entry.ExperienceTargetGoals[task] = targetGoal
			changed = true
		}
		if task != entry.OriginTaskID && !slices.Contains(entry.AllowedTaskIDs, task) {
			entry.AllowedTaskIDs = append(entry.AllowedTaskIDs, task)
			changed = true
		}
		if !slices.Contains(binding.VisibleEvidenceRefs, ref) {
			addExperienceVisibility(binding, ref)
			changed = true
		}
		receipt = ExperienceAccessReceipt{EvidenceRef: ref, TaskID: task, BindingRevision: binding.BindingRevision, Status: "task_access_granted"}
		return changed, nil
	})
	if err != nil {
		return ExperienceAccessReceipt{}, err
	}
	return receipt, nil
}

func experienceObjectScope(entry Entry, task string) map[string]string {
	if goal, ok := entry.ExperienceTargetGoals[task]; ok {
		scope := maps.Clone(entry.ObjectScope)
		scope["goal_id"] = goal
		return scope
	}
	return entry.ObjectScope
}

type ExperienceAccessReceipt struct {
	EvidenceRef     string `json:"evidence_ref"`
	TaskID          string `json:"task_id"`
	BindingRevision int    `json:"binding_revision"`
	Status          string `json:"status"`
}

func RevokeExperienceTask(ctx context.Context, path, ref, task, subject, purpose string) (ExperienceAccessReceipt, error) {
	var receipt ExperienceAccessReceipt
	err := editExperienceCatalog(ctx, path, func(c *Catalog) (bool, error) {
		entry, err := releasedExperience(c, ref)
		if err != nil {
			return false, err
		}
		auth, binding, err := experienceDeliveryTarget(c, task, subject, purpose)
		if err != nil {
			return false, err
		}
		scope := maps.Clone(entry.ObjectScope)
		scope["goal_id"] = binding.ObjectScope["goal_id"]
		if task == entry.OriginTaskID || entry.ExperiencePurpose != purpose || !maps.Equal(scope, binding.ObjectScope) ||
			!slices.Contains(entry.AllowedSubjects, auth.SubjectID) ||
			!slices.Contains(entry.AllowedRecipients, auth.RecipientProfile) {
			return false, errors.New("仅可撤销此主体向接收任务授予的复用权限")
		}
		changed := slices.Contains(entry.AllowedTaskIDs, task) || slices.Contains(binding.VisibleEvidenceRefs, ref)
		if changed {
			entry.AllowedTaskIDs = slices.DeleteFunc(entry.AllowedTaskIDs, func(id string) bool { return id == task })
			delete(entry.ExperienceTargetGoals, task)
			binding.VisibleEvidenceRefs = slices.DeleteFunc(binding.VisibleEvidenceRefs, func(id string) bool { return id == ref })
			binding.BindingRevision++
		}
		receipt = ExperienceAccessReceipt{EvidenceRef: ref, TaskID: task, BindingRevision: binding.BindingRevision, Status: "task_access_revoked"}
		return changed, nil
	})
	if err != nil {
		return ExperienceAccessReceipt{}, err
	}
	return receipt, nil
}

func RevokeExperience(ctx context.Context, path, ref string) error {
	return editExperienceCatalog(ctx, path, func(c *Catalog) (bool, error) {
		entry, err := releasedExperience(c, ref)
		if err != nil {
			return false, err
		}
		if entry.FactStatus == "rejected" {
			return false, nil
		}
		entry.FactStatus = "rejected"
		for i := range c.TaskBindings {
			b := &c.TaskBindings[i]
			if slices.Contains(b.VisibleEvidenceRefs, ref) {
				b.VisibleEvidenceRefs = slices.DeleteFunc(b.VisibleEvidenceRefs, func(s string) bool { return s == ref })
				b.BindingRevision++
			}
		}
		return true, nil
	})
}

func releasedExperience(c *Catalog, ref string) (*Entry, error) {
	for i := range c.Entries {
		e := &c.Entries[i]
		if e.EvidenceRef == ref && e.IsExperience() && e.ExperienceReview != nil && e.ExperienceConditions != nil {
			return e, nil
		}
	}
	return nil, errors.New("已审核经验引用不存在")
}

func experienceDeliveryTarget(c *Catalog, task, subject, purpose string) (Authorization, *TaskBinding, error) {
	err := errors.New("当前目录未登记该主体、任务与用途的读取授权")
	for _, a := range c.Authorizations {
		if a.SubjectID != subject || !slices.Contains(a.TaskIDs, task) || !slices.Contains(a.Purposes, purpose) {
			continue
		}
		for i := range c.TaskBindings {
			b := &c.TaskBindings[i]
			if b.TaskID == task && b.ObjectScope["goal_id"] != "" && slices.Contains(b.AllowedPurposes, purpose) {
				return a, b, nil
			}
		}
	}
	return Authorization{}, nil, err
}

func addExperienceVisibility(binding *TaskBinding, ref string) {
	binding.VisibleEvidenceRefs = append(binding.VisibleEvidenceRefs, ref)
	binding.BindingRevision++
}

func editExperienceCatalog(ctx context.Context, path string, edit func(*Catalog) (bool, error)) error {
	return updateExperienceCatalog(ctx, path, nil, edit)
}

func updateExperienceCatalog(ctx context.Context, path string, initial *Catalog, edit func(*Catalog) (bool, error)) error {
	if path == "" {
		return errors.New("必须提供受信知识目录")
	}
	lock, err := filelock.AcquireExclusive(ctx, path+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	info, err := os.Lstat(path)
	creating := errors.Is(err, os.ErrNotExist) && initial != nil
	store := NewStore(path)
	var c Catalog
	var expected string
	if creating {
		c = *initial
	} else {
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			return errors.New("经验操作需要本机权限为 0600 的常规目录文件")
		}
		state, err := store.Current()
		if err != nil {
			return err
		}
		c, expected = state.Catalog, state.Digest
	}
	changed, err := edit(&c)
	if err != nil || !changed {
		return err
	}
	c.GovernanceRevision++
	c.AuthorizationRevision++
	c.DeliveryPolicyRevision++
	c.IndexRevision = fmt.Sprintf("experience_%d", time.Now().UTC().UnixNano())
	body, err := MarshalCatalog(c)
	if err != nil {
		return err
	}
	if _, err := ParseCatalog(body); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".experience-catalog-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(body)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if creating {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.New("知识目录已由其他操作创建，请按最新目录重新确认")
		}
	} else if digest, err := store.FileDigest(); err != nil || digest != expected {
		return errors.New("知识目录已变更，请按最新目录重新确认")
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func taskContextMatches(registered, requested map[string][]string) bool {
	count := len(requested)
	if _, ok := requested[DimensionResourceKind]; ok {
		count--
	}
	if len(registered) == 0 || len(registered) != count {
		return false
	}
	for dim, tags := range registered {
		values := requested[dim]
		if len(tags) != len(values) {
			return false
		}
		for _, tag := range tags {
			if !slices.Contains(values, tag) {
				return false
			}
		}
	}
	return true
}
