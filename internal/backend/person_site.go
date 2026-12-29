package backend

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

//go:embed person_site.html
var personSiteHTML []byte

//go:embed person_site.js
var personSiteJS []byte

const (
	personRPID           = "teda-person.localhost"
	personSiteHostPrefix = "teda-person.localhost"
	personSessionCookie  = "teda_person_session"
	personSessionTTL     = 15 * time.Minute
	personChallengeTTL   = 5 * time.Minute
	personMaxSessions    = 64
	personMaxChallenges  = 64
	personMaxBody        = 64 << 10
	personSiteCSP        = "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'none'; font-src 'none'; base-uri 'none'; form-action 'none'; object-src 'none'; frame-ancestors 'none'"
	personNavCSP         = "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

type personAppRuntime struct {
	mu         sync.Mutex
	sessions   map[[32]byte]*personSession
	challenges map[[32]byte]*personChallenge
	signCounts map[string]uint32
}

var personRuntimeRegistry sync.Map // map[*Service]*personAppRuntime

func personRuntimeFor(s *Service) *personAppRuntime {
	if v, ok := personRuntimeRegistry.Load(s); ok {
		return v.(*personAppRuntime)
	}
	rt := &personAppRuntime{
		sessions: map[[32]byte]*personSession{}, challenges: map[[32]byte]*personChallenge{},
		signCounts: map[string]uint32{},
	}
	actual, _ := personRuntimeRegistry.LoadOrStore(s, rt)
	return actual.(*personAppRuntime)
}

type personSession struct {
	csrf, credentialID, entryID, personID, role   string
	instanceID, workspaceID, spaceID, projectRef  string
	roleRevision, authGeneration, entryGeneration uint64
	origin                                        string
	expiresAt                                     time.Time
	scopeAccepted                                 bool
}

type personChallenge struct {
	session                                                    webauthn.SessionData
	instanceID, origin, rpID, workspaceID, spaceID, projectRef string
	authGeneration                                             uint64
	expiresAt                                                  time.Time
}

type personWebAuthnUser struct {
	handle []byte
	creds  []webauthn.Credential
}

func (u *personWebAuthnUser) WebAuthnID() []byte                         { return u.handle }
func (u *personWebAuthnUser) WebAuthnName() string                       { return "person" }
func (u *personWebAuthnUser) WebAuthnDisplayName() string                { return "person" }
func (u *personWebAuthnUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

func personSiteEndpoint(endpoint webEndpoint) (host, origin, port string, ok bool) {
	_, port, err := net.SplitHostPort(endpoint.host)
	if err != nil || !validConcretePort(port) {
		return "", "", "", false
	}
	host = personSiteHostPrefix + ":" + port
	return host, "http://" + host, port, true
}

// wrapPersonSite 隔离本人专用 Host 与通用后台，并在通用 Host 的 /person 提供无个人数据导航。
func (s *Service) wrapPersonSite(next http.Handler, opts HandlerOptions, endpoint webEndpoint) http.Handler {
	host, origin, _, ok := personSiteEndpoint(endpoint)
	if !ok {
		return next
	}
	ps := &personSite{svc: s, host: host, origin: origin}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPersonSiteHostname(r.Host) {
			ps.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/person" {
			if !loopbackHost(r.Host) {
				writePersonText(w, http.StatusForbidden, "forbidden")
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if r.Header.Get("Origin") != "" {
				writePersonText(w, http.StatusForbidden, "forbidden")
				return
			}
			personNavHeaders(w)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, "<!doctype html><html lang=zh-CN><head><meta charset=utf-8><meta name=viewport content=\"width=device-width,initial-scale=1\"><title>TEDA 本人入口</title></head><body><main><h1>TEDA 本人入口</h1><p>本人待办只在独立站点中验证和查看。</p><p><a href=\""+origin+"/\" rel=\"noopener\">打开本人只读入口</a></p><p style=\"font-size:0.9em;color:#555\">此页面不含任何个人数据。</p></main></body></html>")
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isPersonSiteHostname(rawHost string) bool {
	h := rawHost
	if host, _, err := net.SplitHostPort(rawHost); err == nil {
		h = host
	}
	return strings.EqualFold(h, personSiteHostPrefix)
}

type personSite struct {
	svc          *Service
	host, origin string
}

func writePersonText(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg)
}

func personSecurityHeaders(w http.ResponseWriter, csp string) {
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
}

func personNavHeaders(w http.ResponseWriter) { personSecurityHeaders(w, personNavCSP) }

func writePersonJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	personSecurityHeaders(w, "default-src 'none'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (ps *personSite) webauthn() (*webauthn.WebAuthn, error) {
	return webauthn.New(&webauthn.Config{
		RPID: personRPID, RPDisplayName: "TEDA Person Read Only", RPOrigins: []string{ps.origin},
	})
}

func (ps *personSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != ps.host {
		writePersonText(w, http.StatusForbidden, "forbidden")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != ps.origin {
		writePersonText(w, http.StatusForbidden, "forbidden")
		return
	}
	if sec := r.Header.Get("Sec-Fetch-Site"); sec != "" && sec != "same-origin" && sec != "none" {
		topNav := r.URL.Path == "/" && r.Method == http.MethodGet &&
			(sec == "cross-site" || sec == "same-site") &&
			r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
		if !topNav {
			writePersonText(w, http.StatusForbidden, "forbidden")
			return
		}
	}
	switch {
	case r.URL.Path == "/" && r.Method == http.MethodGet:
		personSecurityHeaders(w, personSiteCSP)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(personSiteHTML)
	case r.URL.Path == "/person.js" && r.Method == http.MethodGet:
		personSecurityHeaders(w, "default-src 'none'; frame-ancestors 'none'")
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(personSiteJS)
	case r.URL.Path == "/api/session" && r.Method == http.MethodGet:
		ps.handleSession(w, r)
	case r.URL.Path == "/api/login/options" && r.Method == http.MethodPost:
		ps.handleLoginOptions(w, r)
	case r.URL.Path == "/api/login/verify" && r.Method == http.MethodPost:
		ps.handleLoginVerify(w, r)
	case r.URL.Path == "/api/scope/accept" && r.Method == http.MethodPost:
		ps.handleScopeAccept(w, r)
	case r.URL.Path == "/api/items" && r.Method == http.MethodPost:
		ps.handleItems(w, r)
	case r.URL.Path == "/api/item" && r.Method == http.MethodPost:
		ps.handleItem(w, r)
	case r.URL.Path == "/api/project-plan" && r.Method == http.MethodPost:
		ps.handleProjectPlan(w, r)
	case r.URL.Path == "/api/logout" && r.Method == http.MethodPost:
		ps.handleLogout(w, r)
	default:
		writePersonText(w, http.StatusNotFound, "not found")
	}
}

func (ps *personSite) requirePostOrigin(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost || r.Header.Get("Origin") != ps.origin {
		writePersonJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return false
	}
	if mt := r.Header.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(mt), "application/json") {
		writePersonJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "invalid"})
		return false
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(ReadTimeout))
	return true
}

func readPersonBody(r *http.Request) ([]byte, bool) {
	if r.Body == nil {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, personMaxBody+1))
	if err != nil || len(b) > personMaxBody {
		return nil, false
	}
	return b, true
}

func strictDecodePerson(raw []byte, dst any) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return false
	}
	return true
}

func randomPersonToken() (string, [32]byte, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", [32]byte{}, err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), sha256.Sum256([]byte(base64.RawURLEncoding.EncodeToString(buf[:]))), nil
}

func personTokenKey(token string) [32]byte { return sha256.Sum256([]byte(token)) }

func (ps *personSite) currentSession(r *http.Request) (*personSession, string) {
	ck, err := r.Cookie(personSessionCookie)
	if err != nil || ck.Value == "" {
		return nil, ""
	}
	rt := personRuntimeFor(ps.svc)
	key := personTokenKey(ck.Value)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	s := rt.sessions[key]
	if s == nil {
		return nil, ""
	}
	if !time.Now().Before(s.expiresAt) || s.instanceID != ps.svc.instanceID || s.origin != ps.origin {
		delete(rt.sessions, key)
		return nil, ""
	}
	c := *s
	return &c, keyString(key)
}

func keyString(k [32]byte) string { return hex.EncodeToString(k[:]) }

func setPersonSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: personSessionCookie, Value: token, Path: "/api", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: int(personSessionTTL.Seconds()),
	})
}

func clearPersonSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: personSessionCookie, Value: "", Path: "/api", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func (ps *personSite) cleanupChallengesLocked(now time.Time) {
	for k, c := range personRuntimeFor(ps.svc).challenges {
		if !now.Before(c.expiresAt) {
			delete(personRuntimeFor(ps.svc).challenges, k)
		}
	}
}

func (ps *personSite) handleLoginOptions(w http.ResponseWriter, r *http.Request) {
	if !ps.requirePostOrigin(w, r) {
		return
	}
	if _, ok := readPersonBody(r); !ok {
		writePersonJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
		return
	}
	now := time.Now()
	cfg, err := loadCollabConfig(ps.svc.cfg.CollabConfigPath)
	if err != nil || validateCollabConfig(cfg, now) != nil || cfg.WorkspaceID != ps.svc.boardWorkspaceID() ||
		!cfg.ExpiresAt.After(now) || ps.svc.collabProject(cfg.ProjectRef) == nil {
		writePersonJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not_ready"})
		return
	}
	if _, err := readPersonLedger(r.Context(), ps.svc.cfg.CollabConfigPath, cfg.SpaceID); err != nil {
		writePersonJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not_ready"})
		return
	}
	wa, err := ps.webauthn()
	if err != nil {
		writePersonJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not_ready"})
		return
	}
	assertion, session, err := wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil || len(session.Challenge) == 0 {
		writePersonJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not_ready"})
		return
	}
	var idBuf [32]byte
	if _, err := rand.Read(idBuf[:]); err != nil {
		writePersonJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not_ready"})
		return
	}
	id := base64.RawURLEncoding.EncodeToString(idBuf[:])
	key := personTokenKey(id)
	rt := personRuntimeFor(ps.svc)
	rt.mu.Lock()
	ps.cleanupChallengesLocked(now)
	if len(rt.challenges) >= personMaxChallenges {
		rt.mu.Unlock()
		writePersonJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not_ready"})
		return
	}
	rt.challenges[key] = &personChallenge{
		session: *session, instanceID: ps.svc.instanceID, origin: ps.origin, rpID: personRPID,
		workspaceID: cfg.WorkspaceID, spaceID: cfg.SpaceID, projectRef: cfg.ProjectRef,
		authGeneration: cfg.Generation, expiresAt: now.Add(personChallengeTTL),
	}
	rt.mu.Unlock()
	writePersonJSON(w, http.StatusOK, map[string]any{"challenge_id": id, "options": assertion})
}

func (ps *personSite) handleLoginVerify(w http.ResponseWriter, r *http.Request) {
	if !ps.requirePostOrigin(w, r) {
		return
	}
	body, ok := readPersonBody(r)
	if !ok {
		writePersonJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
		return
	}
	var req struct {
		ChallengeID string          `json:"challenge_id"`
		Credential  json.RawMessage `json:"credential"`
	}
	if !strictDecodePerson(body, &req) || req.ChallengeID == "" || len(req.Credential) == 0 || len(req.Credential) > 32<<10 {
		writePersonJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
		return
	}
	now := time.Now()
	rt := personRuntimeFor(ps.svc)
	key := personTokenKey(req.ChallengeID)
	rt.mu.Lock()
	ch := rt.challenges[key]
	if ch != nil {
		delete(rt.challenges, key) // 单次使用：无论成功或失败都立即失效
	}
	rt.mu.Unlock()
	if ch == nil || !now.Before(ch.expiresAt) || ch.instanceID != ps.svc.instanceID ||
		ch.origin != ps.origin || ch.rpID != personRPID || ch.session.UserVerification != protocol.VerificationRequired {
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_ready"})
		return
	}
	cfg, err := loadCollabConfig(ps.svc.cfg.CollabConfigPath)
	if err != nil || validateCollabConfig(cfg, now) != nil || cfg.WorkspaceID != ps.svc.boardWorkspaceID() ||
		!cfg.ExpiresAt.After(now) || ps.svc.collabProject(cfg.ProjectRef) == nil ||
		ch.workspaceID != cfg.WorkspaceID || ch.spaceID != cfg.SpaceID ||
		ch.projectRef != cfg.ProjectRef || ch.authGeneration != cfg.Generation {
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_ready"})
		return
	}
	raw, err := readPersonLedger(r.Context(), ps.svc.cfg.CollabConfigPath, cfg.SpaceID)
	if err != nil {
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_ready"})
		return
	}
	pl, err := decodePersonAccess(snapshotField(raw, "person_access"))
	if err != nil {
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_ready"})
		return
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(bytes.NewReader(req.Credential))
	if err != nil {
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_ready"})
		return
	}
	wa, err := ps.webauthn()
	if err != nil {
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_ready"})
		return
	}
	var matched *personAccessEntry
	user, cred, err := wa.ValidatePasskeyLogin(func(rawID, userHandle []byte) (webauthn.User, error) {
		rawIDEnc, uhEnc := encodeB64URL(rawID), encodeB64URL(userHandle)
		for i := range pl.Entries {
			e := &pl.Entries[i]
			if e.CredentialID != rawIDEnc || e.UserHandle != uhEnc || !e.active(now) ||
				e.WorkspaceID != cfg.WorkspaceID || e.SpaceID != cfg.SpaceID || e.ProjectRef != cfg.ProjectRef ||
				e.AuthGeneration != cfg.Generation || !roleConfigured(cfg, e.Role, e.RoleRevision) {
				continue
			}
			pub, err1 := decodeB64URL(e.PublicKey)
			aaguid, _ := decodeB64URL(e.AAGUID)
			if err1 != nil {
				continue
			}
			var sc uint32
			rt.mu.Lock()
			sc = rt.signCounts[e.CredentialID]
			rt.mu.Unlock()
			if e.SignCount > sc {
				sc = e.SignCount
			}
			transport := make([]protocol.AuthenticatorTransport, 0, len(e.Transports))
			for _, t := range e.Transports {
				transport = append(transport, protocol.AuthenticatorTransport(t))
			}
			c := webauthn.Credential{
				ID: rawID, PublicKey: pub, AttestationType: e.AttestationType, Transport: transport,
				Flags:         webauthn.CredentialFlags{BackupEligible: e.BackupEligible, BackupState: e.BackupState},
				Authenticator: webauthn.Authenticator{AAGUID: aaguid, SignCount: sc},
			}
			matched = e
			return &personWebAuthnUser{handle: userHandle, creds: []webauthn.Credential{c}}, nil
		}
		return nil, errPersonAccessDenied
	}, ch.session, parsed)
	if err != nil || matched == nil || user == nil || cred == nil || cred.Authenticator.CloneWarning ||
		!cred.Flags.UserVerified || !cred.Flags.UserPresent {
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "not_ready"})
		return
	}
	rt.mu.Lock()
	if n := cred.Authenticator.SignCount; n > rt.signCounts[matched.CredentialID] {
		rt.signCounts[matched.CredentialID] = n
	}
	rt.mu.Unlock()
	// 新登录总是替换旧会话，切换账号不沿用旧页面数据。
	if old, err := r.Cookie(personSessionCookie); err == nil && old.Value != "" {
		rt.mu.Lock()
		delete(rt.sessions, personTokenKey(old.Value))
		rt.mu.Unlock()
	}
	token, tokenHash, err := randomPersonToken()
	if err != nil {
		writePersonJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not_ready"})
		return
	}
	csrf, _, err := randomPersonToken()
	if err != nil {
		writePersonJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not_ready"})
		return
	}
	expires := now.Add(personSessionTTL)
	if matched.ExpiresAt.Before(expires) {
		expires = matched.ExpiresAt
	}
	if cfg.ExpiresAt.Before(expires) {
		expires = cfg.ExpiresAt
	}
	sess := &personSession{
		csrf: csrf, credentialID: matched.CredentialID, entryID: matched.EntryID, personID: matched.PersonID,
		role: matched.Role, instanceID: ps.svc.instanceID, workspaceID: cfg.WorkspaceID,
		spaceID: cfg.SpaceID, projectRef: cfg.ProjectRef, roleRevision: matched.RoleRevision,
		authGeneration: matched.AuthGeneration, entryGeneration: matched.EntryGeneration,
		origin: ps.origin, expiresAt: expires, scopeAccepted: false,
	}
	rt.mu.Lock()
	for k, old := range rt.sessions {
		if !now.Before(old.expiresAt) {
			delete(rt.sessions, k)
		}
	}
	if len(rt.sessions) >= personMaxSessions {
		rt.mu.Unlock()
		writePersonJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not_ready"})
		return
	}
	rt.sessions[tokenHash] = sess
	rt.mu.Unlock()
	setPersonSessionCookie(w, token)
	writePersonJSON(w, http.StatusOK, map[string]any{
		"authenticated": true, "scope_accepted": false, "csrf": csrf,
		"scope": personScopeJSON(matched.ProjectRef, matched.PersonID, matched.Role),
	})
}

func personScopeJSON(projectRef, personID, role string) map[string]any {
	return map[string]any{
		"read_only": true, "project_ref": projectRef, "person_id": personID,
		"role": role, "purpose": personAccessPurposeRead,
	}
}

func (ps *personSite) sessionJSON(s *personSession) map[string]any {
	return map[string]any{
		"authenticated": true, "scope_accepted": s.scopeAccepted, "csrf": s.csrf,
		"scope": personScopeJSON(s.projectRef, s.personID, s.role),
	}
}

func (ps *personSite) requireSession(w http.ResponseWriter, r *http.Request, needCSRF bool) (*personSession, bool) {
	if !ps.requirePostOrigin(w, r) {
		return nil, false
	}
	if _, ok := readPersonBody(r); !ok {
		writePersonJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
		return nil, false
	}
	sess, _ := ps.currentSession(r)
	if sess == nil {
		clearPersonSessionCookie(w)
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return nil, false
	}
	if needCSRF {
		got := r.Header.Get("X-TEDA-Person-CSRF")
		if len(got) == 0 || subtle.ConstantTimeCompare([]byte(got), []byte(sess.csrf)) != 1 {
			writePersonJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return nil, false
		}
	}
	return sess, true
}

func (ps *personSite) handleSession(w http.ResponseWriter, r *http.Request) {
	sess, _ := ps.currentSession(r)
	if sess == nil {
		clearPersonSessionCookie(w)
		writePersonJSON(w, http.StatusOK, map[string]any{"authenticated": false, "scope_accepted": false})
		return
	}
	scope, err := ps.svc.resolveSessionScope(r.Context(), sess, personAccessPurposeRead)
	if err != nil {
		rt := personRuntimeFor(ps.svc)
		if ck, e := r.Cookie(personSessionCookie); e == nil && ck.Value != "" {
			rt.mu.Lock()
			delete(rt.sessions, personTokenKey(ck.Value))
			rt.mu.Unlock()
		}
		clearPersonSessionCookie(w)
		writePersonJSON(w, http.StatusOK, map[string]any{"authenticated": false, "scope_accepted": false})
		return
	}
	_ = scope
	writePersonJSON(w, http.StatusOK, ps.sessionJSON(sess))
}

func (ps *personSite) handleScopeAccept(w http.ResponseWriter, r *http.Request) {
	sess, ok := ps.requireSession(w, r, true)
	if !ok {
		return
	}
	scope, err := ps.svc.resolveSessionScope(r.Context(), sess, personAccessPurposeRead)
	if err != nil {
		clearPersonSessionCookie(w)
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	rt := personRuntimeFor(ps.svc)
	ck, _ := r.Cookie(personSessionCookie)
	rt.mu.Lock()
	if live := rt.sessions[personTokenKey(ck.Value)]; live != nil {
		live.scopeAccepted = true
		sess.scopeAccepted = true
	}
	rt.mu.Unlock()
	_ = scope
	writePersonJSON(w, http.StatusOK, ps.sessionJSON(sess))
}

func personItemJSON(it personItem) map[string]any {
	out := map[string]any{
		"task_id": it.TaskID, "request_ref": it.RequestRef, "goal_id": it.GoalID,
		"goal_revision": it.GoalRevision, "request_revision": it.RequestRevision,
		"title": it.Title, "status": it.Status, "expires_at": it.ExpiresAt.UTC().Format(time.RFC3339),
	}
	if it.Reminder != "" {
		out["reminder"] = it.Reminder
	}
	if it.Verification != nil {
		out["verification"] = map[string]any{
			"request_ref":  it.Verification.RequestRef,
			"service_name": it.Verification.ServiceName, "method": it.Verification.Method,
			"purpose": it.Verification.Purpose, "status": it.Verification.Status,
			"expires_at": it.Verification.ExpiresAt.UTC().Format(time.RFC3339),
		}
	}
	return out
}

// personItemDetailJSON 只供成功的 POST /api/item 使用：在列表投影之外附带已核对的实物只读视图。
// 列表接口沿用 personItemJSON，拒绝或无效响应只有通用错误，均不带实物元数据。
func personItemDetailJSON(it personItem) map[string]any {
	out := personItemJSON(it)
	if it.Artifact != nil {
		out["artifact"] = map[string]any{
			"build_kind": it.Artifact.BuildKind, "candidate_id": it.Artifact.CandidateID,
			"digest": it.Artifact.Digest, "status": it.Artifact.Status,
		}
	}
	return out
}

func (ps *personSite) handleItems(w http.ResponseWriter, r *http.Request) {
	sess, ok := ps.requireSession(w, r, true)
	if !ok {
		return
	}
	scope, err := ps.svc.resolvePerson(r.Context(), verifiedPerson{tokenHash: personTokenKeyCookie(r)}, personAccessPurposeRead)
	if err != nil {
		ps.dropSession(w, r)
		return
	}
	if !sess.scopeAccepted {
		writePersonJSON(w, http.StatusForbidden, map[string]string{"error": "scope_required"})
		return
	}
	items, err := ps.svc.listPersonItems(r.Context(), scope)
	if err != nil {
		ps.dropSession(w, r)
		return
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, personItemJSON(it))
	}
	writePersonJSON(w, http.StatusOK, map[string]any{"items": out})
}

func personTokenKeyCookie(r *http.Request) [32]byte {
	ck, err := r.Cookie(personSessionCookie)
	if err != nil {
		return [32]byte{}
	}
	return personTokenKey(ck.Value)
}

// dropRequestSession 只按原请求携带的会话键作废服务端记录，不写浏览器 Cookie。
func (ps *personSite) dropRequestSession(r *http.Request) {
	if ck, err := r.Cookie(personSessionCookie); err == nil && ck.Value != "" {
		rt := personRuntimeFor(ps.svc)
		rt.mu.Lock()
		delete(rt.sessions, personTokenKey(ck.Value))
		rt.mu.Unlock()
	}
}

// dropSession 供列表等非详情路由沿用：作废原请求的会话，并清除浏览器 Cookie。
func (ps *personSite) dropSession(w http.ResponseWriter, r *http.Request) {
	ps.dropRequestSession(r)
	clearPersonSessionCookie(w)
	writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
}

func (ps *personSite) handleItem(w http.ResponseWriter, r *http.Request) {
	if !ps.requirePostOrigin(w, r) {
		return
	}
	body, ok := readPersonBody(r)
	if !ok {
		writePersonJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
		return
	}
	sess, _ := ps.currentSession(r)
	if sess == nil {
		// 详情的 401 只拒绝当次请求，不写浏览器 Cookie：迟到的旧响应不得清除或覆盖重新登录后的会话。
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	got := r.Header.Get("X-TEDA-Person-CSRF")
	if len(got) == 0 || subtle.ConstantTimeCompare([]byte(got), []byte(sess.csrf)) != 1 {
		writePersonJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	var req struct {
		TaskID     string `json:"task_id"`
		RequestRef string `json:"request_ref"`
	}
	if !strictDecodePerson(body, &req) || req.TaskID == "" || req.RequestRef == "" {
		writePersonJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
		return
	}
	scope, err := ps.svc.resolvePerson(r.Context(), verifiedPerson{tokenHash: personTokenKeyCookie(r)}, personAccessPurposeRead)
	if err != nil {
		ps.dropRequestSession(r)
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	if !sess.scopeAccepted {
		writePersonJSON(w, http.StatusForbidden, map[string]string{"error": "scope_required"})
		return
	}
	it, found, err := ps.svc.getPersonItem(r.Context(), scope, personItemRef{TaskID: req.TaskID, RequestRef: req.RequestRef})
	if err != nil {
		ps.dropRequestSession(r)
		writePersonJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	if !found {
		// 不可见与不存在统一表现。
		writePersonJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	writePersonJSON(w, http.StatusOK, map[string]any{"item": personItemDetailJSON(it)})
}

func (ps *personSite) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !ps.requirePostOrigin(w, r) {
		return
	}
	_ = r.Body.Close()
	if ck, err := r.Cookie(personSessionCookie); err == nil && ck.Value != "" {
		rt := personRuntimeFor(ps.svc)
		rt.mu.Lock()
		delete(rt.sessions, personTokenKey(ck.Value))
		rt.mu.Unlock()
	}
	clearPersonSessionCookie(w)
	writePersonJSON(w, http.StatusOK, map[string]any{"authenticated": false, "scope_accepted": false})
}

var _ = context.Background
var _ = hex.EncodeToString
