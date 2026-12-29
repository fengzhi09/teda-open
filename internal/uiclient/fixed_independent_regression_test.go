package uiclient

import (
	"context"
	"net/http"
	"testing"
)

func TestFixedIndependentSemanticCodes(t *testing.T) {
	for _, code := range []string{"ConsentRequired", "PlanStale", "PlanMismatch", "ModelRejected"} {
		t.Run(code, func(t *testing.T) {
			c := newClient(t, problemHandler(http.StatusConflict, code, "token=synthetic-secret", false), nil)
			_, err := callCaps(context.Background(), c, nil)
			assertCode(t, err, code, http.StatusConflict)
		})
	}
}

func TestFixedIndependentNestedNullRejected(t *testing.T) {
	c := newClient(t, echoHandler(func(b map[string]any) { b["workspace_label"] = nil }), nil)
	_, err := callCaps(context.Background(), c, nil)
	assertCode(t, err, CodeProtocol, http.StatusOK)
}
