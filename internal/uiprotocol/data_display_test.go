package uiprotocol

import (
	"strings"
	"testing"
)

func TestDecodeDataDisplayReadArgs(t *testing.T) {
	const valid = `{"api_version":"1","request_id":"r","workspace_id":"ws","instance_id":"b","query":{"version":1,"template":"bar","source":"project_progress"}}`
	const query = `{"version":1,"template":"bar","source":"project_progress"}`
	args, err := DecodeDataDisplayReadArgs([]byte(valid))
	if err != nil || args.WorkspaceID != "ws" || args.InstanceID != "b" || string(args.Query) != query {
		t.Fatalf("展示请求未保留身份或 query：%+v, %v", args, err)
	}
	for _, raw := range []string{
		strings.Replace(valid, `"workspace_id":"ws"`, `"workspace_id":"elsewhere","workspace_id":"ws"`, 1),
		strings.Replace(valid, `"instance_id":"b"`, `"Instance_ID":"b"`, 1),
		strings.Replace(valid, `"query":`+query, `"query":null`, 1),
		strings.Replace(valid, `"query":`+query, `"query":[]`, 1),
		strings.Replace(valid, `"workspace_id":"ws",`, "", 1),
		strings.Replace(valid, `"instance_id":"b",`, "", 1),
		valid + `{}`,
	} {
		if _, err := DecodeDataDisplayReadArgs([]byte(raw)); err == nil {
			t.Errorf("接受无效展示请求：%s", raw)
		}
	}
}
