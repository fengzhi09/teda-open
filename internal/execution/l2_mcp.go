package execution

import (
	"context"
	"errors"

	"teda/internal/runmodel"
)

type l2MCPTurn struct {
	ctx       context.Context
	resources *BoxLiteResources
}

func (st *runState) beginL2MCPObservation(ctx context.Context, planMode bool, resources *BoxLiteResources) context.CancelFunc {
	if planMode {
		return func() {}
	}
	turnCtx, finish := context.WithCancel(ctx)
	st.mcpTurn.Store(&l2MCPTurn{ctx: turnCtx, resources: resources})
	return finish
}

// ProbeL2MCP looks up one executing run and observes its own managed gateway.
func (e *Executor) ProbeL2MCP(ctx context.Context, query runmodel.L2MCPQuery) runmodel.L2MCPObservation {
	out := runmodel.L2MCPObservation{State: runmodel.L2MCPUnknown}
	if e == nil || query.WorkspaceID == "" || query.WorkspaceID != e.cfg.WorkspaceID || query.Task == "" || query.GrantEpoch == 0 || ctx.Err() != nil {
		return out
	}
	name, err := containerName(query.Run)
	if err != nil {
		return out
	}
	st, stopping := e.lookup(name)
	if st == nil || st.id.Task != query.Task || st.id.Run != query.Run || st.id.GrantEpoch != query.GrantEpoch {
		return out
	}
	turn := st.mcpTurn.Load()
	if turn == nil {
		return out
	}
	out.NativeSessionObserved = st.subagents.rootSession() != ""
	switch {
	case stopping || turn.ctx.Err() != nil:
		out.State = runmodel.L2MCPInactive
		return out
	case turn.resources == nil:
		out.State = runmodel.L2MCPNoGateway
		return out
	}
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	stopCancellation := context.AfterFunc(turn.ctx, cancel)
	defer stopCancellation()
	tools, err := turn.resources.ListTools(request)
	current, nowStopping := e.lookup(name)
	out.NativeSessionObserved = st.subagents.rootSession() != ""
	switch {
	case current != st || nowStopping || turn.ctx.Err() != nil:
		out.State = runmodel.L2MCPInactive
	case ctx.Err() != nil:
		out.State = runmodel.L2MCPUnavailable
	case errors.Is(err, errBoxLiteResourceRevoked):
		out.State = runmodel.L2MCPInactive
	case err != nil:
		out.State = runmodel.L2MCPUnavailable
	default:
		out.State, out.Tools = runmodel.L2MCPAvailable, tools
	}
	return out
}
