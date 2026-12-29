package uiprotocol

import "testing"

func TestWebResourceStrictRequest(t *testing.T) {
	good := `{"instance_id":"i","workspace_id":"w","action":"read","target":"交付.txt"}`
	if got, err := DecodeWebResourceRequest([]byte(good)); err != nil || got.Target != "交付.txt" {
		t.Fatal(got, err)
	}
	for _, raw := range []string{`null`, `[]`, `{}`, good + `{}`, good[:len(good)-1] + `,"target":"other"}`, good[:len(good)-1] + `,"extra":"x"}`, `{"instance_id":"i","workspace_id":"w","action":"run","target":"file.txt"}`, `{"instance_id":"i","workspace_id":"w","action":"read","target":null}`} {
		if _, err := DecodeWebResourceRequest([]byte(raw)); err == nil {
			t.Fatal(raw)
		}
	}
}
