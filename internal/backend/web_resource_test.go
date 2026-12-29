package backend

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"teda/internal/uiprotocol"
)

func TestWebResourceAuthentication(t *testing.T) {
	s := newWebTestServer(t)
	s.open()
	cookie, session, _, _ := s.session(nil)
	base := http.Header{"Content-Type": {"application/json"}, "Origin": {s.origin}, "Cookie": {cookie.String()}, WebCSRFHeader: {session.CSRF}}
	raw, _ := json.Marshal(map[string]string{"instance_id": session.InstanceID, "workspace_id": s.svc.boardWorkspaceID(), "action": "read", "target": "note.txt"})
	for _, test := range []struct {
		name, value string
		status      int
	}{{"Origin", "https://evil.invalid", 403}, {"Cookie", "", 401}, {WebCSRFHeader, "", 403}, {uiprotocol.UIRevisionHeader, "unknown", 400}, {"Authorization", "Bearer agent", 403}, {"Content-Type", "text/plain", 415}} {
		h := base.Clone()
		h.Set(test.name, test.value)
		resp, body := s.do(http.MethodPost, "/web/resource", string(raw), h, "")
		if resp.StatusCode != test.status {
			t.Fatalf("%s: %d %s", test.name, resp.StatusCode, body)
		}
	}
	for _, body := range []string{string(raw[:len(raw)-1]) + `,"action":"read"}`, string(raw[:len(raw)-1]) + `,"extra":"x"}`, strings.Replace(string(raw), session.InstanceID, "other", 1), strings.Replace(string(raw), s.svc.boardWorkspaceID(), "other", 1)} {
		resp, _ := s.do(http.MethodPost, "/web/resource", body, base, "")
		if resp.StatusCode == 200 {
			t.Fatalf("accepted %s", body)
		}
	}
	for _, path := range []string{"/web/resource?", "/web/%72esource"} {
		resp, _ := s.do(http.MethodPost, path, string(raw), base, "")
		if resp.StatusCode == 200 {
			t.Fatal(path)
		}
	}
}
