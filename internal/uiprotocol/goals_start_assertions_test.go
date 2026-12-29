package uiprotocol

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestGoalsStartArgsAssertionsRoundTripAndOmitEmpty(t *testing.T) {
	args := GoalsStartArgs{
		baseArgs:                  baseArgs{APIVersion: APIVersion, RequestID: "req-gs-assert"},
		CommandID:                 "cmd-gs-assert",
		ExpectedBackendInstanceID: "b-assert",
		Confirmed:                 true,
		TopicTitle:                "断言议题",
		Draft:                     GoalStartDraft{Title: "断言目标", Objective: "验证断言透传"},
		SuiteID:                   SuiteCodingID,
		SuiteRevision:             SuiteCodingRevision,
		Assertions: []ChatGoalAssertion{
			{Kind: "file_contains", Name: "readme", Path: "README.md", Text: "ok"},
			{Kind: "json_equals", Path: "pkg/value.json", JSONPath: []string{"value"}, Value: json.RawMessage(`{"expected":1}`)},
		},
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal GoalsStartArgs: %v", err)
	}
	var decoded GoalsStartArgs
	if err := DecodeStrict(raw, &decoded); err != nil {
		t.Fatalf("DecodeStrict GoalsStartArgs: %v", err)
	}
	if !reflect.DeepEqual(decoded.Assertions, args.Assertions) {
		t.Fatalf("Assertions 往返不符：got=%+v want=%+v", decoded.Assertions, args.Assertions)
	}

	args.Assertions = nil
	raw, err = json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal without assertions: %v", err)
	}
	if strings.Contains(string(raw), `"assertions"`) {
		t.Fatalf("空 Assertions 必须省略，got %s", raw)
	}
}

// TestGoalsStartArgsAssertionsLegacyJSONCompatible 核对协议 DTO 换型不改变既有线上格式：
// 旧后台 goalcheck.Assertion 产生的 JSON 必须仍能严格解码，且重新编码得到同一份数据。
func TestGoalsStartArgsAssertionsLegacyJSONCompatible(t *testing.T) {
	raw := []byte(`{
		"api_version":"` + APIVersion + `",
		"request_id":"req-gs-legacy",
		"command_id":"cmd-gs-legacy",
		"expected_backend_instance_id":"b-legacy",
		"confirmed":true,
		"topic_title":"兼容议题",
		"draft":{"title":"兼容目标","objective":"验证旧格式兼容"},
		"suite_id":"` + SuiteCodingID + `",
		"suite_revision":"` + SuiteCodingRevision + `",
		"assertions":[
			{"kind":"file_contains","name":"文档","path":"README.md","text":"ok"},
			{"kind":"json_equals","name":"版本","path":"pkg/value.json","json_path":["meta","version"],"value":{"expected":1}}
		]
	}`)
	var args GoalsStartArgs
	if err := DecodeStrict(raw, &args); err != nil {
		t.Fatalf("DecodeStrict 旧格式断言: %v", err)
	}
	want := []ChatGoalAssertion{
		{Kind: "file_contains", Name: "文档", Path: "README.md", Text: "ok"},
		{Kind: "json_equals", Name: "版本", Path: "pkg/value.json", JSONPath: []string{"meta", "version"}, Value: json.RawMessage(`{"expected":1}`)},
	}
	if !reflect.DeepEqual(args.Assertions, want) {
		t.Fatalf("旧格式断言解码不符：got=%+v want=%+v", args.Assertions, want)
	}
	again, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal 兼容断言: %v", err)
	}
	var canonical GoalsStartArgs
	if err := DecodeStrict(again, &canonical); err != nil {
		t.Fatalf("DecodeStrict 重编码结果: %v", err)
	}
	if !reflect.DeepEqual(canonical.Assertions, want) {
		t.Fatalf("重编码不得改变断言数据：got=%+v want=%+v", canonical.Assertions, want)
	}
}
