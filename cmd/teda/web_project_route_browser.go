package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"teda/internal/backend"
)

const webRouteBrowserLifetime = 30 * time.Minute

func webCookieListenerID(host string) string {
	// Browsers share cookies across ports on a host.
	digest := sha256.Sum256([]byte(host))
	return hex.EncodeToString(digest[:8])
}

func webProjectCookiePrefix(host string) string {
	return "teda_webproject_" + webCookieListenerID(host) + "_"
}

func (h *webProjectsHandler) routeBrowserCookieName() string {
	return "teda_route_browser_" + webCookieListenerID(h.host)
}

func (h *webProjectsHandler) routeBrowser(r *http.Request) string {
	name := h.routeBrowserCookieName()
	cookies := r.CookiesNamed(name)
	if len(cookies) != 1 || h.seal == nil {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(cookies[0].Value)
	if err != nil {
		return ""
	}
	payload, err := h.seal.Open(nil, nil, raw, []byte(name))
	expiry, nonce, ok := strings.Cut(string(payload), ":")
	deadline, parseErr := strconv.ParseInt(expiry, 10, 64)
	if err != nil || parseErr != nil || !ok || len(nonce) != 32 || deadline <= time.Now().Unix() {
		return ""
	}
	return nonce
}

// The directory loads before any parallel project session bootstraps.
func (h *webProjectsHandler) issueRouteBrowser(w http.ResponseWriter, r *http.Request) {
	if h.creator == nil || h.seal == nil || h.routeBrowser(r) != "" {
		return
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return
	}
	expires := time.Now().Add(webRouteBrowserLifetime)
	name := h.routeBrowserCookieName()
	payload := strconv.FormatInt(expires.Unix(), 10) + ":" + string(nonce[:])
	value := base64.RawURLEncoding.EncodeToString(h.seal.Seal(nil, nil, []byte(payload), []byte(name)))
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: webProjectsPath, Expires: expires,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
	})
}

type webRouteSessionKey struct {
	browser [32]byte
	project string
}

type webRouteSessionBinding struct {
	tokenDigest [32]byte
	csrfDigest  [32]byte
	instanceID  string
}

type webRouteSession struct {
	binding webRouteSessionBinding
	expires time.Time
}

func makeWebRouteSessionBinding(token, csrf, instance string) webRouteSessionBinding {
	return webRouteSessionBinding{
		tokenDigest: sha256.Sum256([]byte(token)), csrfDigest: sha256.Sum256([]byte(csrf)), instanceID: instance,
	}
}

func (h *webProjectsHandler) routeSessionBeforeRequest(r *http.Request, project string) webRouteSessionBinding {
	browser := h.routeBrowser(r)
	if browser == "" {
		return webRouteSessionBinding{}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.routeSessionLocked(sha256.Sum256([]byte(browser)), project)
}

func (h *webProjectsHandler) rememberRouteSession(r *http.Request, project, token string, session backend.WebSessionOut, before webRouteSessionBinding) {
	browser := h.routeBrowser(r)
	now := time.Now()
	if browser == "" || !now.Before(session.ExpiresAt) {
		return
	}
	digest := sha256.Sum256([]byte(browser))
	after := makeWebRouteSessionBinding(token, session.CSRF, session.InstanceID)
	h.mu.Lock()
	defer h.mu.Unlock()
	// A delayed session response must not replace a handoff the hub already accepted.
	if current := h.routeSessionLocked(digest, project); current != before && current != after {
		return
	}
	if h.routeSessions == nil {
		h.routeSessions = make(map[webRouteSessionKey]webRouteSession)
	}
	for key, session := range h.routeSessions {
		if !now.Before(session.expires) {
			delete(h.routeSessions, key)
		}
	}
	key := webRouteSessionKey{browser: digest, project: project}
	if _, exists := h.routeSessions[key]; !exists && len(h.routeSessions) >= 1024 {
		return
	}
	h.routeSessions[key] = webRouteSession{binding: after, expires: earlierRouteDeadline(session.ExpiresAt, now.Add(webRouteBrowserLifetime))}
}

func (h *webProjectsHandler) forgetRouteSession(r *http.Request, project, token string) {
	browser := h.routeBrowser(r)
	if browser == "" {
		return
	}
	key := webRouteSessionKey{browser: sha256.Sum256([]byte(browser)), project: project}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.routeSessions[key].binding.tokenDigest == sha256.Sum256([]byte(token)) {
		delete(h.routeSessions, key)
	}
}

func (h *webProjectsHandler) routeSessionLocked(browser [32]byte, project string) webRouteSessionBinding {
	session := h.routeSessions[webRouteSessionKey{browser: browser, project: project}]
	if !time.Now().Before(session.expires) {
		return webRouteSessionBinding{}
	}
	return session.binding
}

func earlierRouteDeadline(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
