package backend

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"teda/internal/runmodel"
	"teda/internal/uiprotocol"
)

// debugEndpoint 由 newTaskServer 记录，供绕过 uiclient 的原始 HTTP 用例使用。
var debugEndpoint string

// postRaw 以原始 HTTP 发出一次三字段请求并返回响应。
func postRaw(t *testing.T, name string, args any) *http.Response {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	// 入参结构体自带的空公共字段会被这里覆盖，保证 request_id 合法。
	fields["api_version"], fields["request_id"] = json.RawMessage(`"1"`), json.RawMessage(`"r-raw"`)
	funcArgs, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(uiprotocol.Request{FuncName: name, FuncAuth: "token-0123456789", FuncArgs: funcArgs})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(debugEndpoint, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// rawProblem 直接核对错误响应的 HTTP 状态与稳定错误码，不经 uiclient 的说明映射。
func rawProblem(t *testing.T, name string, args any) (int, string) {
	t.Helper()
	resp := postRaw(t, name, args)
	defer resp.Body.Close()
	var out uiprotocol.ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("%s 错误响应不是 JSON：%v", name, err)
	}
	return resp.StatusCode, out.Error.Code
}

// TestTaskHTTPResponsesPassStrictContract 固定一个回归：每个任务函数的成功响应都必须能被
// uiclient 的严格解码读进对应 DTO。顶层输出必须嵌入 Base，时间必须是字符串而不是 time.Time。
func TestTaskHTTPResponsesPassStrictContract(t *testing.T) {
	client, _ := newTaskServer(t, &fakeStack{verdict: runmodel.VerdictVerified})
	submit := taskSubmitArgs("c-contract", "合同回归")
	first := callOK[uiprotocol.TaskDetailOut](t, client, uiprotocol.FuncTasksSubmit, submit)
	done := waitStage(t, client, first.TaskID, "succeeded")
	cases := []struct {
		name string
		args any
		out  any
	}{
		{uiprotocol.FuncTasksSubmit, submit, &uiprotocol.TaskDetailOut{}},
		{uiprotocol.FuncTasksOptions, uiprotocol.TasksOptionsArgs{}, &uiprotocol.TasksOptionsOut{}},
		{uiprotocol.FuncTasksList, uiprotocol.TasksListArgs{}, &uiprotocol.TasksListOut{}},
		{uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: first.TaskID}, &uiprotocol.TaskDetailOut{}},
		{uiprotocol.FuncTasksEvents, uiprotocol.TasksEventsArgs{TaskID: first.TaskID}, &uiprotocol.TasksEventsOut{}},
		{uiprotocol.FuncArtifactsGet, uiprotocol.ArtifactsGetArgs{TaskID: first.TaskID, Ref: done.Verification.ReportRef}, &uiprotocol.ArtifactsGetOut{}},
	}
	for _, tc := range cases {
		resp := postRaw(t, tc.name, tc.args)
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s 原始调用失败：status=%d err=%v", tc.name, resp.StatusCode, err)
		}
		if err := uiprotocol.DecodeStrict(raw, tc.out); err != nil {
			t.Fatalf("%s 响应不合严格合同：%v", tc.name, err)
		}
	}
}
