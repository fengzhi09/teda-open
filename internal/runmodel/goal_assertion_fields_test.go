package runmodel

import (
	"encoding/json"
	"reflect"
	"testing"

	"teda/internal/goalcheck"
)

func TestCloneGoalAssertionsIsolation(t *testing.T) {
	origin := []goalcheck.Assertion{{
		Kind: "json_equals", Path: "a.json", JSONPath: []string{"a", "b"}, Value: json.RawMessage(`[1,2]`),
	}}
	cloned := CloneGoalAssertions(origin)
	if !reflect.DeepEqual(cloned, origin) {
		t.Fatalf("克隆内容不符：got=%+v want=%+v", cloned, origin)
	}
	cloned[0].JSONPath[0] = "mutated"
	cloned[0].Value[0] = '9'
	if origin[0].JSONPath[0] != "a" || origin[0].Value[0] != '[' {
		t.Fatalf("克隆与原值共享底层数据：origin=%+v", origin[0])
	}
	if CloneGoalAssertions(nil) != nil {
		t.Fatalf("空断言克隆应保持 nil")
	}
}
