package person

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Artifact 是冻结产物的标识与内容摘要。标识相同而摘要不同即视为换版。
type Artifact struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}

func (a Artifact) valid() bool {
	return validID(a.ID) && validDigest(a.Digest)
}

// Build 是宿主核对原执行端回执后登记的任务冻结产物，每个任务只保留当前一份。
// Replaced 是这个任务的冻结代次：每换一次产物或任务绑定加一，重复登记当前产物不变。
type Build struct {
	TaskBinding
	Artifact Artifact  `json:"artifact"`
	FrozenAt time.Time `json:"frozen_at"`
	Replaced uint32    `json:"replaced"`
}

func (s *Space) build(taskID string) *Build {
	if i := slices.IndexFunc(s.Builds, func(b Build) bool { return b.TaskID == taskID }); i >= 0 {
		return &s.Builds[i]
	}
	return nil
}

// Freeze 登记或替换任务的冻结产物。宿主先核对原执行端的委托回执和实际产物摘要再调用。
// 同标识异摘要即换版：旧请求不可再接续，旧证据只留在旧请求，不能证明新版。
// 换回早先登记过的产物同样算新代次，旧请求不会恢复；重复登记当前产物不换代。
func (s *Space) Freeze(b TaskBinding, a Artifact, now time.Time) error {
	if err := s.checkBinding(b); err != nil {
		return err
	}
	if !a.valid() {
		return fmt.Errorf("%w: artifact", ErrInvalid)
	}
	now = now.UTC()
	if frozen := s.build(b.TaskID); frozen != nil {
		if frozen.TaskBinding == b && frozen.Artifact == a {
			return nil
		}
		frozen.TaskBinding, frozen.Artifact, frozen.FrozenAt = b, a, now
		frozen.Replaced++
		return nil
	}
	s.Builds = append(s.Builds, Build{TaskBinding: b, Artifact: a, FrozenAt: now})
	return nil
}

// Status 是请求的有效状态。
type Status string

const (
	// StatusPending 表示等待本人接手。
	StatusPending Status = "pending"
	// StatusAccepted 表示本人已接手，尚未交证。
	StatusAccepted Status = "accepted"
	// StatusRejected 表示本人已拒绝，是终态。
	StatusRejected Status = "rejected"
	// StatusCompleted 表示本人已提交规定证据。
	StatusCompleted Status = "completed"

	// StatusExpired 表示已到有效期，由期限推导。
	StatusExpired Status = "expired"
	// StatusSuperseded 表示请求发起后任务换过版，由宿主登记的冻结代次和产物推导。
	StatusSuperseded Status = "superseded"
	// StatusRevoked 表示能力已收回或授权代次已变化，由能力登记推导。
	StatusRevoked Status = "revoked"
)

// stored 报告状态是否由命令写入。后三种状态只在读取时推导，不落盘。
func (st Status) stored() bool {
	return st == StatusPending || st == StatusAccepted || st == StatusRejected || st == StatusCompleted
}

// Invite 是向本人发起的任务内请求。本人由工程、角色和事项从有效能力登记中解析，
// 调用方不能指定。Build 是调用方已核对的冻结产物，须与宿主登记的一致。
type Invite struct {
	RequestID string        `json:"request_id"`
	Role      string        `json:"role"`
	Kind      Kind          `json:"kind"`
	Subject   string        `json:"subject"`
	Purpose   string        `json:"purpose"`
	Build     Artifact      `json:"build"`
	Required  []string      `json:"required,omitempty"`
	TTL       time.Duration `json:"ttl"`
}

func (in *Invite) valid() bool {
	if !validID(in.RequestID) || !validID(in.Role) || !validID(in.Subject) || !in.Kind.Known() || !in.Build.valid() ||
		in.TTL <= 0 || in.TTL > MaxRequestTTL || strings.TrimSpace(in.Purpose) == "" || !validText(in.Purpose, maxTextRunes) ||
		len(in.Required) > maxListLen {
		return false
	}
	for i, k := range in.Required {
		if !validID(k) || slices.Contains(in.Required[:i], k) {
			return false
		}
	}
	return true
}

// Request 是一项任务内的个人请求，绑定原目标修订、任务、本人、角色、授权代次和冻结产物。
// BuildEpoch 记发起邀请时的冻结代次，Aliases 记后来合并进来的邀请编号及其参数摘要。
// 同一待决事项只保留一个未结请求，手机和看板等入口共用它。
type Request struct {
	TaskBinding
	ID         string     `json:"id"`
	Role       string     `json:"role"`
	Kind       Kind       `json:"kind"`
	Subject    string     `json:"subject"`
	Purpose    string     `json:"purpose"`
	Build      Artifact   `json:"build"`
	Required   []string   `json:"required,omitempty"`
	PersonID   string     `json:"person_id"`
	GrantEpoch uint64     `json:"grant_epoch"`
	Digest     string     `json:"digest"`
	BuildEpoch uint32     `json:"build_epoch"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	Status     Status     `json:"status"`
	AcceptedAt *time.Time `json:"accepted_at,omitempty"`
	Evidence   *Evidence  `json:"evidence,omitempty"`
	Aliases    []Alias    `json:"aliases,omitempty"`
}

// Alias 是一个曾合并到某请求的邀请编号及其参数摘要。编号和摘要一起持久化后，
// 同号同参的重放回到原请求，同号异参报冲突，都不会另建请求。
type Alias struct {
	InviteID string `json:"invite_id"`
	Digest   string `json:"digest"`
}

func (s *Space) request(id string) *Request {
	if i := slices.IndexFunc(s.Requests, func(r Request) bool { return r.ID == id }); i >= 0 {
		return &s.Requests[i]
	}
	return nil
}

// invited 返回以 inviteID 发起或合并进来的原请求，以及当时登记的参数摘要。
func (s *Space) invited(inviteID string) (*Request, string) {
	if r := s.request(inviteID); r != nil {
		return r, r.Digest
	}
	for i := range s.Requests {
		r := &s.Requests[i]
		for _, al := range r.Aliases {
			if al.InviteID == inviteID {
				return r, al.Digest
			}
		}
	}
	return nil, ""
}

// current 返回请求在 now 的有效状态。本人已拒绝后不再推导；
// 其余请求依次核对授权代次、冻结代次与产物和有效期，推导出的状态连同原因一起返回。
// 冻结代次在发起时固定：任务换过版就不再恢复，即使之后换回同一标识、同一摘要的产物。
func (s *Space) current(r *Request, now time.Time) (Status, error) {
	if r.Status == StatusRejected {
		return r.Status, nil
	}
	g := s.grant(grantKey{r.PersonID, r.ProjectID, r.Role})
	if g == nil || g.RevokedAt != nil || g.Epoch != r.GrantEpoch || !slices.Contains(g.Kinds, r.Kind) {
		return StatusRevoked, ErrRevoked
	}
	if frozen := s.build(r.TaskID); frozen == nil || frozen.TaskBinding != r.TaskBinding || frozen.Replaced != r.BuildEpoch || frozen.Artifact != r.Build {
		return StatusSuperseded, ErrSuperseded
	}
	if r.Status != StatusCompleted && !now.Before(r.ExpiresAt) {
		return StatusExpired, ErrExpired
	}
	return r.Status, nil
}

// result 生成请求当前的可读回执。失效的请求返回推导出的状态和原因，且不带证据。
func (s *Space) result(r *Request, now time.Time) (Result, error) {
	st, err := s.current(r, now)
	out := Result{
		RequestID: r.ID, Kind: r.Kind, Subject: r.Subject, Status: st, Build: r.Build, ExpiresAt: r.ExpiresAt,
	}
	if err != nil {
		return out, err
	}
	if r.Evidence != nil {
		ev := r.Evidence.clone()
		out.Evidence = &ev
	}
	return out, nil
}

// Invite 向本人发起任务内请求。同号同参返回原请求，同号异参拒绝；
// 同一任务绑定、角色、事项、主题和本人只保留一个未结请求，后到的邀请合并到它，
// 并记下这个邀请编号和参数摘要：之后重放同号邀请仍回到原请求，不会另建请求。
// created 为 false 表示返回的是已有请求。
func (s *Space) Invite(in Invite, b TaskBinding, now time.Time) (Result, bool, error) {
	if err := s.checkBinding(b); err != nil {
		return Result{}, false, err
	}
	if !in.valid() {
		return Result{}, false, fmt.Errorf("%w: invite", ErrInvalid)
	}
	in.Required = slices.Clone(in.Required)
	now = now.UTC()
	sum := digest("invite", in, b)
	if r, bound := s.invited(in.RequestID); r != nil {
		if bound != sum {
			return Result{}, false, fmt.Errorf("%w: invite %s was used with other arguments", ErrConflict, in.RequestID)
		}
		if !sameRequired(r.Required, in.Required) {
			return Result{}, false, fmt.Errorf("%w: invite %s changes required evidence; issue a new revision", ErrConflict, in.RequestID)
		}
		out, err := s.result(r, now)
		return out, false, err
	}
	g, err := s.capable(b.ProjectID, in.Role, in.Kind)
	if err != nil {
		return Result{}, false, err
	}
	frozen := s.build(b.TaskID)
	if frozen == nil || frozen.TaskBinding != b || frozen.Artifact != in.Build {
		return Result{}, false, fmt.Errorf("%w: %s in %s", ErrBuildMismatch, in.Build.ID, b.TaskID)
	}
	for i := range s.Requests {
		r := &s.Requests[i]
		if r.TaskBinding != b || r.Role != in.Role || r.Kind != in.Kind || r.Subject != in.Subject || r.PersonID != g.PersonID {
			continue
		}
		if st, _ := s.current(r, now); st == StatusPending || st == StatusAccepted {
			if !sameRequired(r.Required, in.Required) {
				return Result{}, false, fmt.Errorf("%w: invite %s changes required evidence for %s; issue a new revision", ErrConflict, in.RequestID, r.ID)
			}
			r.Aliases = append(r.Aliases, Alias{InviteID: in.RequestID, Digest: sum})
			out, err := s.result(r, now)
			return out, false, err
		}
	}
	s.Requests = append(s.Requests, Request{
		TaskBinding: b, ID: in.RequestID, Role: in.Role, Kind: in.Kind, Subject: in.Subject, Purpose: in.Purpose,
		Build: in.Build, Required: in.Required, PersonID: g.PersonID, GrantEpoch: g.Epoch, Digest: sum,
		BuildEpoch: frozen.Replaced, CreatedAt: now, ExpiresAt: now.Add(in.TTL), Status: StatusPending,
	})
	out, err := s.result(&s.Requests[len(s.Requests)-1], now)
	return out, true, err
}

// sameRequired 报告两份要求证据清单的成员集合是否相同，忽略顺序。
func sameRequired(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, k := range a {
		if !slices.Contains(b, k) {
			return false
		}
	}
	return true
}

// Result 是按原请求号读到的回执。Evidence 只在本人已交规定证据、
// 且产物仍是任务当前冻结产物时给出；本包没有审批、签收或发布回执。
type Result struct {
	RequestID string    `json:"request_id"`
	Kind      Kind      `json:"kind"`
	Subject   string    `json:"subject"`
	Status    Status    `json:"status"`
	Build     Artifact  `json:"build"`
	ExpiresAt time.Time `json:"expires_at"`
	Evidence  *Evidence `json:"evidence,omitempty"`
}

// Result 供模型侧按原请求号读取获准回执。它重新核对任务绑定、授权代次、冻结代次与产物和期限，
// 是有效实测证据的唯一出口：换版、修订变化、撤权或跨空间的读取都拿不到证据。
// 已合并到本请求的其他邀请号不在这里解析，调用方使用 Invite 返回的原请求号。
func (s *Space) Result(requestID string, b TaskBinding, now time.Time) (Result, error) {
	if err := s.checkBinding(b); err != nil {
		return Result{}, err
	}
	r := s.request(requestID)
	if r == nil {
		return Result{}, fmt.Errorf("%w: %s", ErrNotFound, requestID)
	}
	if r.TaskBinding != b {
		return Result{}, fmt.Errorf("%w: %s", ErrCrossBinding, r.ID)
	}
	return s.result(r, now.UTC())
}
