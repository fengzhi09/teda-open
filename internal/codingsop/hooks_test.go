package codingsop

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestDAGExecuteWithHooksBeforeBlockSkipsDownstream(t *testing.T) {
	type state struct{ ran []string }
	nodes := []NodeSpec{
		{ID: "a", Kind: "rule", Ref: "op.a"},
		{ID: "b", Kind: "rule", Ref: "op.b", DependsOn: []string{"a"}},
		{ID: "c", Kind: "rule", Ref: "op.c", DependsOn: []string{"b"}},
	}
	handlers := map[string]NodeHandler[state]{
		"op.a": func(_ context.Context, s *state) (NodeOutcome, error) {
			s.ran = append(s.ran, "a")
			return NodeOutcome{Status: NodeStatusPassed, Result: "ok"}, nil
		},
		"op.b": func(_ context.Context, s *state) (NodeOutcome, error) {
			s.ran = append(s.ran, "b")
			return NodeOutcome{Status: NodeStatusPassed, Result: "ok"}, nil
		},
		"op.c": func(_ context.Context, s *state) (NodeOutcome, error) {
			s.ran = append(s.ran, "c")
			return NodeOutcome{Status: NodeStatusPassed, Result: "ok"}, nil
		},
	}
	dag, err := NewDAG(nodes, handlers)
	if err != nil {
		t.Fatalf("NewDAG: %v", err)
	}
	var st state
	var seenAfter []string
	blockErr := errors.New("grant epoch revoked")
	traces, err := dag.ExecuteWithHooks(context.Background(), &st, nil, DAGHooks{
		BeforeNode: func(_ context.Context, n NodeSpec) error {
			if n.ID == "b" {
				return blockErr
			}
			return nil
		},
		AfterNode: func(n NodeSpec, tr NodeTrace) {
			seenAfter = append(seenAfter, n.ID+":"+string(tr.Status))
		},
	})
	if !errors.Is(err, blockErr) {
		t.Fatalf("got err %v, want %v", err, blockErr)
	}
	if !reflect.DeepEqual(st.ran, []string{"a"}) {
		t.Fatalf("handlers ran = %v, want [a]", st.ran)
	}
	wantAfter := []string{"a:passed", "b:blocked", "c:skipped"}
	if !reflect.DeepEqual(seenAfter, wantAfter) {
		t.Fatalf("after hooks = %v, want %v", seenAfter, wantAfter)
	}
	if len(traces) != 3 || traces[1].Status != NodeStatusBlocked || traces[2].Status != NodeStatusSkipped {
		t.Fatalf("unexpected traces: %+v", traces)
	}
}
