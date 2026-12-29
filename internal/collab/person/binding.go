package person

import (
	"fmt"
	"slices"
	"time"
)

// TaskBinding 是宿主从受信后台解析出的任务归属：空间、工程、目标修订和任务。
// 调用参数不得自报这份绑定，零值或其他空间的绑定一律拒绝。
type TaskBinding struct {
	SpaceID      string `json:"space_id"`
	ProjectID    string `json:"project_id"`
	GoalID       string `json:"goal_id"`
	GoalRevision uint64 `json:"goal_revision"`
	TaskID       string `json:"task_id"`
}

func (b TaskBinding) valid() bool {
	return validID(b.SpaceID) && validID(b.ProjectID) && validID(b.GoalID) && b.GoalRevision > 0 && validID(b.TaskID)
}

// checkBinding 核对宿主绑定属于本空间且字段完整。
func (s *Space) checkBinding(b TaskBinding) error {
	switch {
	case !b.valid():
		return fmt.Errorf("%w: task binding is empty or malformed", ErrInvalid)
	case b.SpaceID != s.ID:
		return fmt.Errorf("%w: %s is not space %q", ErrCrossBinding, b.SpaceID, s.ID)
	}
	return nil
}

// Kind 是本人可被请求的事项，集合封闭。审批、签收和发布不是可请求事项，
// 只能由受信入口另行取得本人决定。
type Kind string

// KindPlaytest 表示对已核对的冻结产物做实测并提交规定证据。
const KindPlaytest Kind = "playtest"

// Known 报告事项是否在封闭集合内。
func (k Kind) Known() bool {
	return k == KindPlaytest
}

// Capability 是本人在一个工程内以某个角色愿意接受的请求事项。
type Capability struct {
	PersonID  string `json:"person_id"`
	ProjectID string `json:"project_id"`
	Role      string `json:"role"`
	Kinds     []Kind `json:"kinds"`
}

type grantKey struct{ person, project, role string }

func (c Capability) key() grantKey {
	return grantKey{c.PersonID, c.ProjectID, c.Role}
}

func validKinds(kinds []Kind) bool {
	if len(kinds) == 0 || len(kinds) > maxListLen {
		return false
	}
	for i, k := range kinds {
		if !k.Known() || slices.Contains(kinds[:i], k) {
			return false
		}
	}
	return true
}

// Grant 是已登记的能力及其授权代次。撤权后重新登记会换新代次，旧代次的请求不可接续。
type Grant struct {
	Capability
	Epoch     uint64     `json:"epoch"`
	BoundAt   time.Time  `json:"bound_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

func (g *Grant) clone() Grant {
	out := *g
	out.Kinds = slices.Clone(g.Kinds)
	return out
}

func (s *Space) grant(k grantKey) *Grant {
	if i := slices.IndexFunc(s.Grants, func(g Grant) bool { return g.key() == k }); i >= 0 {
		return &s.Grants[i]
	}
	return nil
}

// capable 返回工程内以该角色公开此项请求的唯一有效能力。
// 没有或有多位本人时都拒绝，调用方不能自行指定本人。
func (s *Space) capable(projectID, role string, kind Kind) (*Grant, error) {
	var found *Grant
	for i := range s.Grants {
		g := &s.Grants[i]
		if g.ProjectID == projectID && g.Role == role && g.RevokedAt == nil && slices.Contains(g.Kinds, kind) {
			if found != nil {
				return nil, fmt.Errorf("%w: %s in %s", ErrAmbiguous, role, projectID)
			}
			found = g
		}
	}
	if found == nil {
		return nil, fmt.Errorf("%w: %s in %s", ErrNoCapability, role, projectID)
	}
	return found, nil
}

// Bind 登记或更新本人能力。已撤权的登记重新激活时换新代次；
// 仍有效的登记只增减事项时不换代次。
func (s *Space) Bind(c Capability, now time.Time) (Grant, error) {
	if !validID(c.PersonID) || !validID(c.ProjectID) || !validID(c.Role) || !validKinds(c.Kinds) {
		return Grant{}, fmt.Errorf("%w: capability", ErrInvalid)
	}
	c.Kinds = slices.Clone(c.Kinds)
	now = now.UTC()
	if g := s.grant(c.key()); g != nil {
		switch {
		case g.RevokedAt == nil && slices.Equal(g.Kinds, c.Kinds):
		case g.RevokedAt == nil:
			g.Kinds = c.Kinds
		default:
			g.Kinds, g.Epoch, g.BoundAt, g.RevokedAt = c.Kinds, s.nextEpoch(), now, nil
		}
		return g.clone(), nil
	}
	s.Grants = append(s.Grants, Grant{Capability: c, Epoch: s.nextEpoch(), BoundAt: now})
	return s.Grants[len(s.Grants)-1].clone(), nil
}

// Revoke 收回一项能力，未结请求随即失效。重复收回不报错。
func (s *Space) Revoke(personID, projectID, role string, now time.Time) error {
	g := s.grant(grantKey{personID, projectID, role})
	if g == nil {
		return fmt.Errorf("%w: capability", ErrNotFound)
	}
	if g.RevokedAt == nil {
		at := now.UTC()
		g.RevokedAt = &at
	}
	return nil
}
