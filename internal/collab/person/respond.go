package person

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Action 是本人对请求的答复动作。
type Action string

const (
	// ActionAccept 表示本人接手。
	ActionAccept Action = "accept"
	// ActionReject 表示本人拒绝。
	ActionReject Action = "reject"
	// ActionSubmit 表示本人提交规定证据。
	ActionSubmit Action = "submit"
)

func (a Action) known() bool {
	return a == ActionAccept || a == ActionReject || a == ActionSubmit
}

// EvidenceRef 是一项证据的引用。摘要在入库前由宿主对证据内容核对后填写。
type EvidenceRef struct {
	Key    string `json:"key"`
	Digest string `json:"digest"`
}

// Evidence 是本人提交的实测证据。
type Evidence struct {
	Note string        `json:"note,omitempty"`
	Refs []EvidenceRef `json:"refs,omitempty"`
}

func (e *Evidence) valid() bool {
	if !validText(e.Note, maxTextRunes) || len(e.Refs) > 2*maxListLen ||
		strings.TrimSpace(e.Note) == "" && len(e.Refs) == 0 {
		return false
	}
	for i, ref := range e.Refs {
		if !validID(ref.Key) || !validDigest(ref.Digest) {
			return false
		}
		if slices.ContainsFunc(e.Refs[:i], func(other EvidenceRef) bool { return other.Key == ref.Key }) {
			return false
		}
	}
	return true
}

func (e Evidence) clone() Evidence {
	e.Refs = slices.Clone(e.Refs)
	return e
}

func (e Evidence) has(key string) bool {
	return slices.ContainsFunc(e.Refs, func(ref EvidenceRef) bool { return ref.Key == key })
}

// Answer 是本人答复的正文，属于不可信输入：只有请求号、动作、所指产物和证据，
// 没有本人、任务或状态字段；只有提交动作携带产物和证据。
type Answer struct {
	RequestID string   `json:"request_id"`
	Action    Action   `json:"action"`
	Build     Artifact `json:"build"`
	Evidence  Evidence `json:"evidence"`
}

// Respond 由受信宿主在核验入口身份后转交本人的答复，personID 取自宿主认证的入口，
// 不从 Answer 取；模型侧拿不到本方法。答复须出自请求的本人和任务范围，授权仍有效；
// 提交所指的产物须与请求冻结的产物同标识、同摘要。
//
// 返回 error 时状态不变。advanced 只在本次答复首次推进请求时为 true：接手和拒绝各只有
// 第一次有效，证据只收下第一份，相同的证据重报不推进，不同的证据报冲突且不覆盖。
// 拒绝是终态，未接手不能交证。请求因换版、到期或撤权失效后，答复一律报错且不留证据，
// 迟到证据的归档由宿主另行处理。
func (s *Space) Respond(personID string, a Answer, b TaskBinding, now time.Time) (Result, bool, error) {
	if err := s.checkBinding(b); err != nil {
		return Result{}, false, err
	}
	if !validID(personID) || !validID(a.RequestID) || !a.Action.known() {
		return Result{}, false, fmt.Errorf("%w: answer", ErrInvalid)
	}
	if a.Action == ActionSubmit {
		if !a.Evidence.valid() {
			return Result{}, false, fmt.Errorf("%w: evidence", ErrInvalid)
		}
	} else if a.Build != (Artifact{}) || a.Evidence.Note != "" || len(a.Evidence.Refs) > 0 {
		return Result{}, false, fmt.Errorf("%w: only submit carries the build and evidence", ErrInvalid)
	}
	now = now.UTC()
	r := s.request(a.RequestID)
	if r == nil {
		return Result{}, false, fmt.Errorf("%w: %s", ErrNotFound, a.RequestID)
	}
	if r.TaskBinding != b {
		return Result{}, false, fmt.Errorf("%w: %s", ErrCrossBinding, r.ID)
	}
	if personID != r.PersonID {
		return Result{}, false, fmt.Errorf("%w: %s", ErrPerson, personID)
	}
	st, err := s.current(r, now)
	if err != nil {
		return Result{}, false, err
	}
	if st == StatusRejected {
		return Result{}, false, fmt.Errorf("%w: %s", ErrRejected, r.ID)
	}
	advanced := false
	switch a.Action {
	case ActionAccept:
		if st != StatusPending && st != StatusAccepted {
			return Result{}, false, fmt.Errorf("%w: %s", ErrClosed, r.ID)
		}
		if st == StatusPending {
			at := now
			r.Status, r.AcceptedAt, advanced = StatusAccepted, &at, true
		}
	case ActionReject:
		if st == StatusCompleted {
			return Result{}, false, fmt.Errorf("%w: %s", ErrClosed, r.ID)
		}
		r.Status, advanced = StatusRejected, true
	case ActionSubmit:
		if a.Build != r.Build {
			return Result{}, false, fmt.Errorf("%w: answer names %s, request froze %s", ErrBuildMismatch, a.Build.ID, r.Build.ID)
		}
		if st == StatusPending {
			return Result{}, false, fmt.Errorf("%w: %s", ErrNotAccepted, r.ID)
		}
		for _, k := range r.Required {
			if !a.Evidence.has(k) {
				return Result{}, false, fmt.Errorf("%w: %s in %s", ErrEvidenceIncomplete, k, r.ID)
			}
		}
		if st == StatusAccepted {
			ev := a.Evidence.clone()
			r.Status, r.Evidence, advanced = StatusCompleted, &ev, true
		} else if digest("evidence", *r.Evidence) != digest("evidence", a.Evidence) {
			return Result{}, false, fmt.Errorf("%w: %s already holds other evidence", ErrConflict, r.ID)
		}
	}
	out, err := s.result(r, now)
	return out, advanced, err
}
