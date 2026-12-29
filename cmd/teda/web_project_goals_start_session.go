package main

import (
	"context"
	"crypto/sha256"
	"time"

	"teda/internal/backend"
	"teda/internal/uiclient"
)

type projectGoalsStartSessionKey struct {
	client *uiclient.ProjectWebClient
	scope  string
	token  [32]byte
}

type projectGoalsStartSession struct {
	binding webRouteSessionBinding
	expires time.Time
	live    context.Context
	revoke  context.CancelFunc
}

func (p webProjectBinding) goalsStartSessionKey(token string) projectGoalsStartSessionKey {
	return projectGoalsStartSessionKey{client: p.client, scope: string(p.cookieScope()), token: sha256.Sum256([]byte(token))}
}

func (h *webProjectsHandler) projectGoalsStartSession(p webProjectBinding, token string) *projectGoalsStartSession {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.goalsStartSessions[p.goalsStartSessionKey(token)]
}

func (h *webProjectsHandler) rememberProjectGoalsStartSession(p webProjectBinding, token string, out backend.WebSessionOut, before *projectGoalsStartSession) {
	now := time.Now()
	key := p.goalsStartSessionKey(token)
	binding := makeWebRouteSessionBinding(token, out.CSRF, out.InstanceID)
	h.mu.Lock()
	defer h.mu.Unlock()
	project, ok := h.projects[p.info.ID]
	if !ok || project.client != p.client || !sameRouteTarget(project.info, p.info) {
		return
	}
	// A late session read cannot restore a generation that logout or handoff replaced.
	current := h.goalsStartSessions[key]
	if current != before || (current != nil && current.binding == binding && current.expires.Equal(out.ExpiresAt)) {
		return
	}
	if current != nil {
		current.revoke()
	}
	if !now.Before(out.ExpiresAt) {
		delete(h.goalsStartSessions, key)
		return
	}
	for key, session := range h.goalsStartSessions {
		if !now.Before(session.expires) {
			session.revoke()
			delete(h.goalsStartSessions, key)
		}
	}
	if h.goalsStartSessions == nil {
		h.goalsStartSessions = make(map[projectGoalsStartSessionKey]*projectGoalsStartSession)
	}
	if current == nil && len(h.goalsStartSessions) >= 1024 {
		return
	}
	live, revoke := context.WithCancel(context.Background())
	h.goalsStartSessions[key] = &projectGoalsStartSession{binding: binding, expires: out.ExpiresAt, live: live, revoke: revoke}
}

func (h *webProjectsHandler) forgetProjectGoalsStartSession(p webProjectBinding, token string) {
	key := p.goalsStartSessionKey(token)
	h.mu.Lock()
	defer h.mu.Unlock()
	if session := h.goalsStartSessions[key]; session != nil {
		session.revoke()
		delete(h.goalsStartSessions, key)
	}
}

func (s *projectGoalsStartSession) requestContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithDeadline(parent, earlierRouteDeadline(s.expires, time.Now().Add(uiclient.DefaultTimeout)))
	stop := context.AfterFunc(s.live, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}
