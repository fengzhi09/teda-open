package uiprotocol

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestTaskDeliveryFunctionsRegisteredAndContract(t *testing.T) {
	want := []string{
		FuncTasksDeliveryRetest,
		FuncTasksDeliveryPreviewList,
		FuncTasksDeliveryPreviewRead,
		FuncTasksCandidateExport,
	}
	if !slices.Equal(TaskDeliveryFunctions, want) {
		t.Fatalf("TaskDeliveryFunctions = %v, want %v", TaskDeliveryFunctions, want)
	}
	for _, fn := range want {
		if !slices.Contains(SupportedFunctions, fn) {
			t.Fatalf("SupportedFunctions 缺少 %s", fn)
		}
		if !IsTaskDeliveryFunction(fn) {
			t.Fatalf("IsTaskDeliveryFunction(%s) 应为 true", fn)
		}
		if IsTaskFunction(fn) {
			t.Fatalf("%s 不应混入基础 TaskFunctions", fn)
		}
	}
	if IsTaskDeliveryFunction(FuncArtifactsGet) || IsTaskDeliveryFunction(FuncTasksGet) {
		t.Fatalf("非交付复测/预览/原生候选导出函数不应被识别为 TaskDeliveryFunction")
	}
}

func TestTaskDeliveryAndPreviewDTOsRejectArbitraryPaths(t *testing.T) {
	// 1. 合法入参（含或不含 expected_backend_instance_id）可通过严格解码。
	retestRaw := `{"api_version":"1","request_id":"r1","expected_backend_instance_id":"b-inst-1","task_id":"t-0123456789abcdef","expected_run":"r-0123456789abcdef","reuse_frozen_copy":true}`
	var retestArgs TaskDeliveryRetestArgs
	if err := DecodeStrict([]byte(retestRaw), &retestArgs); err != nil {
		t.Fatalf("TaskDeliveryRetestArgs decode failed: %v", err)
	}
	if !retestArgs.ReuseFrozenCopy || retestArgs.ExpectedRun != "r-0123456789abcdef" || retestArgs.ExpectedBackendInstanceID != "b-inst-1" {
		t.Fatalf("unexpected retest args: %+v", retestArgs)
	}

	retestNoInstRaw := `{"api_version":"1","request_id":"r1b","task_id":"t-0123456789abcdef","expected_run":"r-0123456789abcdef"}`
	var retestNoInst TaskDeliveryRetestArgs
	if err := DecodeStrict([]byte(retestNoInstRaw), &retestNoInst); err != nil {
		t.Fatalf("TaskDeliveryRetestArgs without instance decode failed: %v", err)
	}

	readRaw := `{"api_version":"1","request_id":"r2","expected_backend_instance_id":"b-inst-1","task_id":"t-0123456789abcdef","expected_run":"r-0123456789abcdef","file_ref":"f-0123456789abcdef01234567","offset":0,"max_bytes":4096}`
	var readArgs TaskDeliveryPreviewReadArgs
	if err := DecodeStrict([]byte(readRaw), &readArgs); err != nil {
		t.Fatalf("TaskDeliveryPreviewReadArgs decode failed: %v", err)
	}
	if readArgs.FileRef != "f-0123456789abcdef01234567" || readArgs.MaxBytes != 4096 || readArgs.ExpectedBackendInstanceID != "b-inst-1" {
		t.Fatalf("unexpected read args: %+v", readArgs)
	}

	// 2. 绝不可传入任何路径、镜像或命令字段（path / rel_path / root / source_root / dir / image / argv / cmd）。
	for _, badKey := range []string{"path", "rel_path", "root", "source_root", "dir", "image", "argv", "cmd"} {
		badRetest := `{"api_version":"1","request_id":"r3a","task_id":"t-0123456789abcdef","expected_run":"r-0123456789abcdef","` + badKey + `":"/etc/passwd"}`
		var rtArgs TaskDeliveryRetestArgs
		if err := DecodeStrict([]byte(badRetest), &rtArgs); err == nil {
			t.Fatalf("TaskDeliveryRetestArgs must reject unknown field %q", badKey)
		}
		badList := `{"api_version":"1","request_id":"r3","task_id":"t-0123456789abcdef","expected_run":"r-0123456789abcdef","` + badKey + `":"/etc/passwd"}`
		var listArgs TaskDeliveryPreviewListArgs
		if err := DecodeStrict([]byte(badList), &listArgs); err == nil {
			t.Fatalf("TaskDeliveryPreviewListArgs must reject unknown field %q", badKey)
		}
		badRead := `{"api_version":"1","request_id":"r4","task_id":"t-0123456789abcdef","expected_run":"r-0123456789abcdef","file_ref":"f-0123456789abcdef01234567","` + badKey + `":"stock.js"}`
		var rArgs TaskDeliveryPreviewReadArgs
		if err := DecodeStrict([]byte(badRead), &rArgs); err == nil {
			t.Fatalf("TaskDeliveryPreviewReadArgs must reject unknown field %q", badKey)
		}
	}

	// 3. 输出 DTO 往返严格解码。
	out := TaskDeliveryRetestOut{
		Base: Base{APIVersion: APIVersion, RequestID: "r5", InstanceID: "b-1"},
		Binding: TaskDeliveryBindingOut{
			TaskID:         "t-0123456789abcdef",
			Run:            "r-0123456789abcdef",
			CandidateID:    "cand-0123456789abcdef0123456789abcdef",
			WorkspaceRef:   "ws-stock",
			BaselineDigest: strings.Repeat("1", 64),
			TreeDigest:     strings.Repeat("2", 64),
			AppliedDigest:  strings.Repeat("3", 64),
			PatchDigest:    strings.Repeat("4", 64),
			ApplyID:        "apply-0123456789abcdef",
			CopyKind:       "applied_copy",
			ReadOnly:       true,
		},
		ChangedPaths:     []string{"stock.js"},
		ScopeOK:          true,
		ReusedFrozenCopy: false,
		SourceUntouched:  true,
		Verdict:          "verified",
		ReportDigest:     strings.Repeat("5", 64),
		Checks:           []TaskDeliveryCheckOut{{Name: "stock-1", ExitCode: 0, OK: true}},
		At:               "2026-12-14T10:00:00Z",
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var got TaskDeliveryRetestOut
	if err := DecodeStrict(b, &got); err != nil {
		t.Fatalf("TaskDeliveryRetestOut DecodeStrict failed: %v", err)
	}
	if !got.SourceUntouched || !got.Binding.ReadOnly || len(got.Checks) != 1 {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
}
