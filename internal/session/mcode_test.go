package session

import (
	"testing"
)

const mcodeFixture = `{"messages":[{"msg_id":"m1","turn_id":"t1","timestamp":1,"role":"user","msg_type":1,"msg_content":"合成用户正文","thinking_content":"不应出现的思考","thinking_duration_ms":12,"raw_json":"不应出现的原始JSON","tool_calls":[],"source":"api"},{"msg_id":"m2","turn_id":"t1","timestamp":2,"role":"assistant","msg_content":"合成回答","thinking_content":"不应出现的思考","raw_json":"不应出现的原始JSON","tool_calls":[{"tool_name":"bash","tool_call_id":"c1","tool_call_status":0,"tool_call_args":"{\"cmd\":\"ls\"}","tool_call_result_data":"合成结果"}]}]}`

func TestDecodeMcodeMessagesDropsSensitiveFields(t *testing.T) {
	msgs, gaps, err := DecodeMcodeMessages([]byte(mcodeFixture))
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("应解析 2 条消息，实际 %d", len(msgs))
	}
	if len(gaps) != 0 {
		t.Fatalf("类型已确认时不应有类型缺口：%v", gaps)
	}
	if len(msgs[1].Tools) != 1 || msgs[1].Tools[0].Name != "bash" || msgs[1].Tools[0].ID != "c1" {
		t.Fatalf("工具调用字段不对：%+v", msgs[1].Tools)
	}
}

func TestDecodeMcodeMessagesRejectsBadJSON(t *testing.T) {
	if _, _, err := DecodeMcodeMessages([]byte("not json")); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
}
