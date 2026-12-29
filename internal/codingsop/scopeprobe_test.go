package codingsop

import (
	"context"
	"errors"
	"testing"
)

func TestProbePlanBound(t *testing.T) {
	req, deps, _, _ := makeGenericFixture(t)
	req.Goal.AllowedPaths = []string{"heading.txt", "extra.txt"}
	before := deps.Implement
	deps.Implement = func(ctx context.Context, r ImplementRequest) (ImplementResult, error) {
		got, err := before(ctx, r)
		got.CandidateFiles["extra.txt"] = "not in plan\n"
		return got, err
	}
	rep, err := Run(context.Background(), req, deps)
	if rep.Verdict != nil && rep.Verdict.Deliverable {
		t.Fatal("delivered extra.txt outside approved plan")
	}
	t.Log("outcome", rep.Status, err)
}
func TestProbeStepBound(t *testing.T) {
	raw := `{"prompt_version":"coding.plan@1","summary":"x","target_files":["a"],"steps":[{"id":"x","summary":"x","target_files":["b"],"verification":"v"}]}`
	if _, err := DecodePlanResponse(raw, []string{"a", "b"}); err == nil {
		t.Fatal("step outside target_files accepted")
	}
}
func TestProbeFailedDependency(t *testing.T) {
	ran := false
	dag, err := NewDAG([]NodeSpec{{ID: "a", Kind: "rule", Ref: "A"}, {ID: "b", Kind: "rule", Ref: "B", DependsOn: []string{"a"}}}, map[string]NodeHandler[int]{
		"A": func(context.Context, *int) (NodeOutcome, error) {
			return NodeOutcome{Status: NodeStatusPassed}, errors.New("check failed")
		},
		"B": func(context.Context, *int) (NodeOutcome, error) { ran = true; return NodeOutcome{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = dag.Execute(context.Background(), new(int), nil)
	if err == nil || ran {
		t.Fatal("handler returned error but successor was run")
	}
}
