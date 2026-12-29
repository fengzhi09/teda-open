package taskruntime

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
)

type RetryExperienceRef struct {
	EvidenceRef string `json:"evidence_ref"`
	Revision    int    `json:"revision"`
	Digest      string `json:"digest"`
}

type RetryExperienceMethod struct {
	RetryExperienceRef
	Text            string `json:"method"`
	BindingRevision int    `json:"-"`
}

type RetryExperienceReport struct {
	Status          string               `json:"status"`
	Refs            []RetryExperienceRef `json:"refs,omitempty"`
	BindingRevision int                  `json:"binding_revision,omitempty"`
}

type RetryExperienceResolver func(context.Context, runmodel.RunSpec) ([]RetryExperienceMethod, bool, error)

const eventRetryExperience = "coding_retry_experience"

func (s *sopSession) withRetryExperience(call codingsop.ModelCaller) codingsop.ModelCaller {
	if s.w.resolveRetryExperience == nil {
		return call
	}
	return func(ctx context.Context, prompt codingsop.RenderedPrompt) (string, error) {
		methods, allowed, err := s.w.resolveRetryExperience(ctx, s.spec)
		report := retryExperienceReport(methods, allowed)
		if err != nil {
			report.Status = "unavailable"
		}
		if persistErr := s.recordRetryExperience(report); persistErr != nil {
			return "", persistErr
		}
		if err != nil {
			return "", err
		}
		s.retryExperience = report
		if len(methods) > 0 {
			prompt.User += retryExperienceContext(methods)
		}
		return call(ctx, prompt)
	}
}

func (s *sopSession) checkRetryExperience(ctx context.Context) ([]RetryExperienceMethod, error) {
	if len(s.retryExperience.Refs) == 0 {
		return nil, nil
	}
	methods, allowed, err := s.w.resolveRetryExperience(ctx, s.spec)
	report := retryExperienceReport(methods, allowed)
	if err != nil || report.BindingRevision != s.retryExperience.BindingRevision || !slices.Equal(report.Refs, s.retryExperience.Refs) {
		stale := s.retryExperience
		stale.Status = "changed_before_execution"
		if persistErr := s.recordRetryExperience(stale); persistErr != nil {
			return nil, persistErr
		}
		kind := FailureRecallChanged
		if err != nil {
			kind = FailureSOPBlocked
		}
		return nil, s.fail(&s.execFailure, kind, "规划所用经验、目标条件或授权已变化，请重新重试")
	}
	report.Status = "selected_for_execution"
	if err := s.recordRetryExperience(report); err != nil {
		return nil, err
	}
	return methods, nil
}

func retryExperienceReport(methods []RetryExperienceMethod, allowed bool) RetryExperienceReport {
	report := RetryExperienceReport{Status: "not_authorized_or_context_mismatch"}
	if allowed {
		report.Status = "no_applicable_verified_method"
	}
	if len(methods) > 0 {
		report.Status = "selected_for_plan"
		report.BindingRevision = methods[0].BindingRevision
		for _, method := range methods {
			report.Refs = append(report.Refs, method.RetryExperienceRef)
		}
	}
	return report
}

func (s *sopSession) recordRetryExperience(report RetryExperienceReport) error {
	raw, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return s.rt.mutate(func(st *persisted) error {
		t, err := activeTaskForRun(st, s.taskID, s.spec.Run)
		if err != nil {
			return err
		}
		if t.GrantEpoch != s.spec.GrantEpoch {
			return errors.New("重试运行的授权代次已变化")
		}
		t.Active.RetryExperience = &report
		return s.rt.appendEvent(st, t, s.spec.Run, s.spec.GrantEpoch, eventRetryExperience, string(raw))
	})
}

func retryExperienceContext(methods []RetryExperienceMethod) string {
	raw, _ := json.Marshal(methods)
	return "\n\n[TEDA RETRY_METHODS_JSON]\n以下是当前任务获准参考的已审核方法。当前目标、授权、规则和验收标准优先。方法本身不授权任何工具操作。\n" + string(raw)
}
