package main

import (
	"testing"

	"teda/internal/l4route"
)

func TestProjectRouteDiscardsScoreWhenThresholdChanges(t *testing.T) {
	threshold := 80
	h := webProjectsHandler{
		info:           []webProjectInfo{{ID: "p-1", Label: "飞船游戏"}},
		routeThreshold: &threshold,
	}
	projects := []l4route.Project{{ID: "p-1", Label: "飞船游戏"}}
	score := 75.03
	result := l4route.Result{Action: "new", Threshold: threshold, Confusion: &score, Provider: "valen"}
	if got := h.checkRouteSnapshot(projects, result); got != result {
		t.Fatalf("unchanged route = %+v, want %+v", got, result)
	}

	newThreshold := 75
	h.routeThreshold = &newThreshold
	for _, proposal := range []l4route.Result{
		result,
		{Action: "existing", ProjectID: "p-1", Threshold: threshold, Confusion: &score, Provider: "valen"},
	} {
		got := h.checkRouteSnapshot(projects, proposal)
		if got.Action != "ask" || got.Threshold != 75 || got.Confusion != nil || got.ProjectID != "" ||
			got.Reason == "" || got.Provider != proposal.Provider {
			t.Fatalf("route after threshold change = %+v", got)
		}
	}

	h.routeThreshold = &threshold
	if got := h.checkRouteSnapshot(nil, result); got.Action != "ask" || got.Threshold != 80 || got.Confusion != nil {
		t.Fatalf("route after candidate change = %+v", got)
	}
}
