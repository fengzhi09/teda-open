package main

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebHostConfigRejectsInvalidJSON(t *testing.T) {
	for _, raw := range []string{
		`null`, `[]`, `{"port":null}`, `{"port":0}`, `{"port":65536}`, `{"port":-3}`,
		`{"port":"4301"}`, `{"port":4.301e3}`, `{"port":4301,"port":4302}`, `{"Port":4301}`,
		`{"port":4301} {}`, `{"port":4301,"host":"0.0.0.0"}`, `{"api_key":"synthetic-not-allowed"}`,
		`{"boxlite_registration":"relative.json"}`, `{"boxlite_registration":null}`,
	} {
		if _, err := decodeWebHostConfig([]byte(raw)); err == nil || strings.Contains(err.Error(), "synthetic-not-allowed") {
			t.Fatalf("unsafe config result for %s: %v", raw, err)
		}
	}
}

func TestWebProjectCookiesAreIsolatedByListener(t *testing.T) {
	block, err := aes.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	seal, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	a := &webProjectsHandler{host: "127.0.0.1:4301", seal: seal}
	b := &webProjectsHandler{host: "127.0.0.1:4302", seal: seal}
	project := webProjectBinding{info: webProjectInfo{ID: "same-project"}}
	request := httptest.NewRequest(http.MethodPost, project.path()+"web/session", nil)
	for _, fixture := range []struct {
		hub   *webProjectsHandler
		token string
	}{{a, "a"}, {b, "b"}} {
		response := httptest.NewRecorder()
		sealed := base64.RawURLEncoding.EncodeToString(seal.Seal(nil, nil, []byte(fixture.token), project.cookieScope()))
		fixture.hub.setProjectCookie(response, project, &http.Cookie{Value: sealed})
		cookie := response.Result().Cookies()[0]
		if strings.HasPrefix(cookie.Name, "teda_project_") {
			t.Fatal("the legacy portal would interpret the new cookie")
		}
		request.AddCookie(cookie)
	}
	request.AddCookie(&http.Cookie{Name: "teda_project_same-project", Value: "legacy"})
	if token, err := a.projectCookie(request, project); err != nil || token != "a" {
		t.Fatalf("wrong first listener token: %q %v", token, err)
	}
	if token, err := b.projectCookie(request, project); err != nil || token != "b" {
		t.Fatalf("wrong second listener token: %q %v", token, err)
	}
	request.AddCookie(&http.Cookie{Name: webProjectCookiePrefix(a.host) + "another-project", Value: "wrong"})
	if _, err := a.projectCookie(request, project); err == nil {
		t.Fatal("another project's cookie was accepted on the same listener")
	}
}
