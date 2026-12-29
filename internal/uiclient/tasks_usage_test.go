package uiclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/runmodel"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

type clientUsageStack struct {
	onExec func(spec runmodel.RunSpec, obs runmodel.Observer) error
}

func (s *clientUsageStack) Prepare(_ context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	dir := filepath.Join(filepath.Dir(spec.Spec.Workspace.Root), "prep", string(spec.Run))
	if err := os.MkdirAll(filepath.Join(dir, "ws"), 0o700); err != nil {
		return runmodel.Preparation{}, err
	}
	return runmodel.Preparation{TaskDir: dir, Workspace: filepath.Join(dir, "ws"), Baseline: runmodel.ArtifactID("base-" + spec.Run)}, nil
}

func (s *clientUsageStack) Execute(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)}
	out := runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}
	if s.onExec != nil {
		if err := s.onExec(spec, obs); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *clientUsageStack) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}

func (s *clientUsageStack) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}, nil
}

func (s *clientUsageStack) Freeze(_ context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	return runmodel.Candidate{
		ID: runmodel.ArtifactID("cand-" + strings.Repeat("12", 16)), Task: spec.Task, Run: spec.Run,
		Baseline: spec.Baseline, BaselineDigest: "b", TreeDigest: "t", PatchDigest: "p",
	}, nil
}

func (s *clientUsageStack) Check(_ context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	return runmodel.VerificationResult{
		Candidate: cand.ID, Run: spec.Run, VerifierDigest: spec.Spec.Verification.Digest,
		Verdict: runmodel.VerdictVerified, Report: "report/" + string(cand.ID),
	}, nil
}

func (s *clientUsageStack) ReadArtifact(_ context.Context, _, _ string, offset uint64) (verification.ArtifactPage, error) {
	return verification.ArtifactPage{Data: []byte(`{"ok":true}`), Next: offset + 11, EOF: true}, nil
}

func TestClientTasksGetRejectsRawReceiptFieldInUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req uiprotocol.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode req: %v", err)
		}
		var args struct {
			RequestID string `json:"request_id"`
		}
		_ = json.Unmarshal(req.FuncArgs, &args)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{"api_version":"1","request_id":"`+args.RequestID+`","instance_id":"b-tampered","task_id":"t-0123456789abcdef","revision":1,"stage":"succeeded","goal":"g","goal_mode":"host","grant_epoch":1,"attempts":1,"profile_ref":"p1","model":"m","workspace_ref":"w","workspace_label":"w","verifier_ref":"v","verifier_digest":"d","profile_digest":"d","created_at":"2026-12-14T10:00:00Z","updated_at":"2026-12-14T10:00:01Z","runs":[],"pending":[],"artifacts":[],"capabilities":{"execution_available":true,"mode":"persistent","reason":"","native_goal":false,"checkpoint_pause":false,"event_budget":500,"max_deadline_seconds":3600},"usage":{"task_id":"t-0123456789abcdef","goal_id":"g1","status":"known","reference_only":true,"runs":1,"phases":1,"unknown_phases":0,"wall_clock_ms":1000,"billable_count":1,"attempts":[{"run":"r-1","attempt":1,"phase":"execute","receipt_id":"raw-leak","model":{},"input":{"known":false,"kind":"unknown","reason":"x"},"output":{"known":false,"kind":"unknown","reason":"x"},"reference":{"known":false,"reason":"x"},"wall_clock_ms":1000}]}}`)
	}))
	t.Cleanup(srv.Close)

	cli, err := uiclient.New(uiclient.Config{URL: srv.URL, Token: token, InstanceID: "b-tampered"})
	if err != nil {
		t.Fatal(err)
	}
	var out uiprotocol.TaskDetailOut
	err = cli.Call(context.Background(), uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: "t-0123456789abcdef"}, &out)
	var uerr *uiclient.Error
	if !errors.As(err, &uerr) || uerr.Code != uiclient.CodeProtocol {
		t.Fatalf("含原始回执字段 receipt_id 的响应必须被客户端严格解码拒绝：got %v", err)
	}
}
