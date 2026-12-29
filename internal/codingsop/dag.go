package codingsop

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

var (
	ErrGraphInvalid   = errors.New("codingsop: invalid graph")
	ErrGraphCycle     = errors.New("codingsop: graph contains cycle")
	ErrMissingDep     = errors.New("codingsop: missing dependency node")
	ErrDuplicateNode  = errors.New("codingsop: duplicate node id")
	ErrMissingHandler = errors.New("codingsop: missing or nil node handler")
)

type NodeStatus string

const (
	NodeStatusRunning  NodeStatus = "running"
	NodeStatusPassed   NodeStatus = "passed"
	NodeStatusFailed   NodeStatus = "failed"
	NodeStatusBlocked  NodeStatus = "blocked"
	NodeStatusSkipped  NodeStatus = "skipped"
	NodeStatusCanceled NodeStatus = "canceled"
	NodeStatusTimedOut NodeStatus = "timed_out"
)

type NodeSpec struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"`
	Ref       string   `json:"ref"`
	DependsOn []string `json:"depends_on,omitempty"`
}

type NodeOutcome struct {
	Status  NodeStatus
	Result  string
	Summary string
}

// NodeHandler 执行单个 DAG 节点；返回 error 时不会放行下游依赖。
type NodeHandler[S any] func(ctx context.Context, state *S) (NodeOutcome, error)

type NodeTrace struct {
	ID        string        `json:"id"`
	Kind      string        `json:"kind"`
	Ref       string        `json:"ref"`
	Status    NodeStatus    `json:"status"`
	Result    string        `json:"result,omitempty"`
	Summary   string        `json:"summary,omitempty"`
	Error     string        `json:"error,omitempty"`
	StartedAt time.Time     `json:"started_at,omitempty"`
	Duration  time.Duration `json:"duration,omitempty"`
}

// DAG 保存已校验拓扑序与处理器方法表，按依赖关系确定性执行。
type DAG[S any] struct {
	order    []NodeSpec
	handlers map[string]NodeHandler[S]
}

// NewDAG 校验节点、依赖与处理器表并生成拓扑序；校验失败前不产生任何副作用。
func NewDAG[S any](nodes []NodeSpec, handlers map[string]NodeHandler[S]) (*DAG[S], error) {
	if len(nodes) == 0 {
		return nil, fmt.Errorf("%w: empty graph", ErrGraphInvalid)
	}
	g := &DAG[S]{handlers: maps.Clone(handlers)}
	if g.handlers == nil {
		g.handlers = map[string]NodeHandler[S]{}
	}

	indexByID := make(map[string]int, len(nodes))
	for i, n := range nodes {
		if strings.TrimSpace(n.ID) == "" {
			return nil, fmt.Errorf("%w: node at index %d has empty id", ErrGraphInvalid, i)
		}
		if strings.TrimSpace(n.Ref) == "" {
			return nil, fmt.Errorf("%w: node %q has empty ref", ErrGraphInvalid, n.ID)
		}
		if _, exists := indexByID[n.ID]; exists {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateNode, n.ID)
		}
		if g.handlers[n.Ref] == nil {
			return nil, fmt.Errorf("%w: node %q ref %q", ErrMissingHandler, n.ID, n.Ref)
		}
		indexByID[n.ID] = i
	}

	inDegree := make([]int, len(nodes))
	dependents := make([][]int, len(nodes))
	for i, n := range nodes {
		seenDep := make(map[string]struct{}, len(n.DependsOn))
		for _, dep := range n.DependsOn {
			depIdx, ok := indexByID[dep]
			if !ok {
				return nil, fmt.Errorf("%w: node %q depends on unknown node %q", ErrMissingDep, n.ID, dep)
			}
			if depIdx == i {
				return nil, fmt.Errorf("%w: node %q depends on itself", ErrGraphCycle, n.ID)
			}
			if _, dup := seenDep[dep]; dup {
				continue
			}
			seenDep[dep] = struct{}{}
			inDegree[i]++
			dependents[depIdx] = append(dependents[depIdx], i)
		}
	}

	ready := make([]int, 0, len(nodes))
	for i, deg := range inDegree {
		if deg == 0 {
			ready = append(ready, i)
		}
	}
	order := make([]NodeSpec, 0, len(nodes))
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		order = append(order, cloneNodeSpec(nodes[cur]))
		for _, nxt := range dependents[cur] {
			if inDegree[nxt]--; inDegree[nxt] == 0 {
				ready = append(ready, nxt)
			}
		}
	}
	if len(order) != len(nodes) {
		var stuck []string
		for i, deg := range inDegree {
			if deg > 0 {
				stuck = append(stuck, nodes[i].ID)
			}
		}
		return nil, fmt.Errorf("%w: nodes %s", ErrGraphCycle, strings.Join(stuck, ", "))
	}
	g.order = order
	return g, nil
}

func cloneNodeSpec(n NodeSpec) NodeSpec {
	n.DependsOn = slices.Clone(n.DependsOn)
	return n
}

// Order 返回拓扑序与依赖列表的深拷贝，修改返回值不会影响图本身。
func (g *DAG[S]) Order() []NodeSpec {
	out := make([]NodeSpec, len(g.order))
	for i, n := range g.order {
		out[i] = cloneNodeSpec(n)
	}
	return out
}

// DAGHooks 为宿主提供逐节点前置校验与后置观察钩子；全为 nil 时与无钩子行为一致。
type DAGHooks struct {
	BeforeNode func(ctx context.Context, node NodeSpec) error
	AfterNode  func(node NodeSpec, trace NodeTrace)
}

// Execute 按拓扑序执行节点；任一依赖未通过则跳过，取消或超时则明确标记并停止后续执行。
func (g *DAG[S]) Execute(ctx context.Context, state *S, now func() time.Time) ([]NodeTrace, error) {
	return g.ExecuteWithHooks(ctx, state, now, DAGHooks{})
}

// ExecuteWithHooks 在每个节点前后调用宿主钩子，支持实时事件记录与每步重查任务代次/停止意图。
func (g *DAG[S]) ExecuteWithHooks(ctx context.Context, state *S, now func() time.Time, hooks DAGHooks) ([]NodeTrace, error) {
	if now == nil {
		now = time.Now
	}
	statusByID := make(map[string]NodeStatus, len(g.order))
	traces := make([]NodeTrace, 0, len(g.order))
	var firstErr error
	recordErr := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}

	for _, node := range g.order {
		trace := NodeTrace{ID: node.ID, Kind: node.Kind, Ref: node.Ref}
		if ctxErr := ctx.Err(); ctxErr != nil {
			trace.Status, trace.Result, trace.Summary = contextNodeStatus(ctxErr, true)
			trace.Error = ctxErr.Error()
			recordErr(ctxErr)
		} else if dep := firstUnpassedDep(node.DependsOn, statusByID); dep != "" {
			trace.Status, trace.Result = NodeStatusSkipped, "skipped"
			trace.Summary = fmt.Sprintf("skipped because dependency %s ended with %s", dep, statusByID[dep])
		} else {
			start := now()
			if hooks.BeforeNode != nil {
				if err := hooks.BeforeNode(ctx, cloneNodeSpec(node)); err != nil {
					trace.StartedAt, trace.Duration = start, now().Sub(start)
					applyNodeError(ctx, &trace, err, NodeStatusBlocked, "blocked", true)
					recordErr(err)
				}
			}
			if trace.Error == "" {
				outcome, err := g.handlers[node.Ref](ctx, state)
				trace.StartedAt, trace.Duration = start, now().Sub(start)
				trace.Status, trace.Result, trace.Summary = outcome.Status, outcome.Result, outcome.Summary
				if err != nil {
					applyNodeError(ctx, &trace, err, NodeStatusFailed, "failed", false)
					recordErr(err)
				} else if trace.Status == "" {
					trace.Status = NodeStatusPassed
				}
			}
		}
		statusByID[node.ID] = trace.Status
		traces = append(traces, trace)
		if hooks.AfterNode != nil {
			hooks.AfterNode(cloneNodeSpec(node), trace)
		}
	}
	return traces, firstErr
}

func applyNodeError(ctx context.Context, trace *NodeTrace, err error, defStatus NodeStatus, defResult string, overwriteSummary bool) {
	trace.Error = err.Error()
	if ctxErr := CancelOrTimeout(ctx, err); ctxErr != nil {
		st, res, sum := contextNodeStatus(ctxErr, false)
		trace.Status = st
		trace.Result = fallbackStr(trace.Result, res)
		trace.Summary = fallbackStr(trace.Summary, sum)
		return
	}
	if trace.Status == "" || trace.Status == NodeStatusPassed {
		trace.Status = defStatus
		trace.Result = fallbackStr(trace.Result, defResult)
	}
	if overwriteSummary {
		trace.Summary = err.Error()
	}
}

func contextNodeStatus(err error, beforeExec bool) (NodeStatus, string, string) {
	status, res, msg := NodeStatusCanceled, "canceled", "canceled before execution"
	if errors.Is(err, context.DeadlineExceeded) {
		status, res, msg = NodeStatusTimedOut, "timed_out", "timed out before execution"
	}
	if !beforeExec {
		msg = err.Error()
	}
	return status, res, msg
}

func firstUnpassedDep(deps []string, statuses map[string]NodeStatus) string {
	for _, dep := range deps {
		if statuses[dep] != NodeStatusPassed {
			return dep
		}
	}
	return ""
}
