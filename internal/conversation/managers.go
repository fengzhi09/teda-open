package conversation

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"
)

// AdviserInstance carries only the identity and lifecycle facts visible to one web session.
type AdviserInstance struct {
	GoalID           string
	UpdatedAt        time.Time
	ID               string
	AgentRef         string
	Stage            string
	ManagedMCPAbsent bool
}

// AdviserInstances observes active Owner state without accessing transcripts or waking any agent.
func (o *Owner) AdviserInstances(scope string) []AdviserInstance {
	if scope == "" {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil
	}
	var out []AdviserInstance
	// 多个对话共享一个独立客户端。优先展示在途请求，空闲对话不能遮住失败或取消。
	stages := []string{StageIdle, StageCancelled, StageFailed, StageStarting, StageResponding}
	priority := 0
	for _, c := range o.convs {
		independent := c.agent == AgentRefL3Model
		if c.managerScope != scope || (!c.adviser && !independent) {
			continue
		}
		c.mu.Lock()
		if independent {
			priority = max(priority, slices.Index(stages, c.stage))
		} else if c.done != nil && c.stage != StageClosed {
			boxLite := c.lastProc != nil && c.lastProc.Backend == boxLiteAdviserBackend
			basicACP := c.boundary != nil && c.rootID != ""
			updated := c.lastActivityAt
			if c.activity.active {
				updated = c.activity.lastEventAt
				if updated.IsZero() {
					updated = c.activity.startedAt
				}
			}
			goalID := ""
			if c.goalScoped && c.goalContext != nil && c.goalContext.GoalID == c.receipts[c.lastID].goalID {
				goalID = c.goalContext.GoalID
			}
			out = append(out, AdviserInstance{
				GoalID: goalID, UpdatedAt: updated,
				ID: adviserInventoryID(scope, c.ref), AgentRef: c.agent, Stage: c.stage, ManagedMCPAbsent: basicACP || boxLite,
			})
		}
		c.mu.Unlock()
	}
	if o.l3Client != nil {
		out = append(out, AdviserInstance{
			ID: adviserInventoryID(scope, "l3-client"), AgentRef: AgentRefL3Model,
			Stage: stages[priority], ManagedMCPAbsent: true,
		})
	}
	slices.SortFunc(out, func(a, b AdviserInstance) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func adviserInventoryID(scope, identity string) string {
	sum := sha256.Sum256([]byte("teda-manager-l3\x00" + scope + "\x00" + identity))
	return "l3-" + hex.EncodeToString(sum[:16])
}
