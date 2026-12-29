package conversation

import (
	"context"
	"errors"

	"teda/internal/boxlite"
)

// GoalTurn is an isolated turn whose context and receipt belong to a Goal ledger.
type GoalTurn struct {
	Context string
	Admit   func(context.Context) bool
	Finish  func(Snapshot)
}

func (o *Owner) runGoalTurn(c *Conversation, req turnReq) {
	if !c.cancelBeforeSend() {
		adviser, configured := o.configuredBoxLiteAdviser(c.agent)
		if configured && req.goalTurn.Admit(c.ctx) {
			forward := adviser.Forward
			adviser.Forward = func(ctx context.Context, call boxlite.Call) (boxlite.Reply, error) {
				if !req.goalTurn.Admit(ctx) {
					return boxlite.Reply{}, errors.New("目标或授权已变化")
				}
				return forward(ctx, call)
			}
			o.turnBoxLiteAdviser(c, req, adviser)
		} else {
			c.mu.Lock()
			if c.stage != StageClosed {
				c.failLocked("本轮目标或授权已变化，未派发顾问。")
			}
			c.mu.Unlock()
		}
	}

	o.mu.Lock()
	c.mu.Lock()
	snap := c.snapshotLocked()
	if !c.boxLiteStopUnconfirmedLocked() {
		delete(o.convs, c.ref)
	}
	c.mu.Unlock()
	o.mu.Unlock()
	c.close()
	req.goalTurn.Finish(snap)
}
