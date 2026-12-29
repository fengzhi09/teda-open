package backend

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/l3model"
	"teda/internal/projectref"
)

var projectPlanErrorStatus = map[string]int{
	"unauthenticated": http.StatusUnauthorized,
	"not_authorized":  http.StatusForbidden,
	"stale":           http.StatusConflict,
	"plan_failed":     http.StatusConflict,
	"not_ready":       http.StatusServiceUnavailable,
	"invalid":         http.StatusBadRequest,
}

type projectPlanPermission struct {
	PersonID        string    `json:"person_id"`
	EntryID         string    `json:"entry_id"`
	EntryGeneration uint64    `json:"entry_generation"`
	GoalID          string    `json:"goal_id"`
	SpecRevision    uint64    `json:"spec_revision"`
	Path            string    `json:"path"`
	Digest          string    `json:"sha256"`
	Generation      uint64    `json:"generation"`
	ExpiresAt       time.Time `json:"expires_at"`
	Model           string    `json:"model"`
	BaseURL         string    `json:"base_url"`
	Purpose         string    `json:"purpose"`
}

type projectPlanRequest struct {
	Action         string `json:"action"`
	InstanceID     string `json:"instance_id"`
	WorkspaceID    string `json:"workspace_id"`
	GoalID         string `json:"goal_id"`
	SpecRevision   uint64 `json:"spec_revision"`
	Ref            string `json:"ref"`
	Text           string `json:"text"`
	CommandID      string `json:"command_id"`
	BudgetApproval string `json:"budget_approval"`
}

type projectPlanAuth struct {
	binding      ProjectRefGoalBinding
	ledgerScope  projectref.Scope
	permission   projectPlanPermission
	title        string
	expiry       time.Time
	id           string
	goalRevision uint64
}

func (ps *personSite) handleProjectPlan(w http.ResponseWriter, r *http.Request) {
	fail := func(code string) {
		status, ok := projectPlanErrorStatus[code]
		if !ok {
			status = http.StatusServiceUnavailable
		}
		writePersonJSON(w, status, map[string]string{"error": code})
	}
	if ps == nil || ps.svc == nil {
		fail("not_ready")
		return
	}
	if !ps.requirePostOrigin(w, r) {
		return
	}
	if r.URL == nil || r.URL.RawQuery != "" || r.URL.ForceQuery {
		fail("invalid")
		return
	}
	raw, ok := readPersonBody(r)
	if !ok {
		fail("invalid")
		return
	}
	var req projectPlanRequest
	if !strictDecodePerson(raw, &req) {
		fail("invalid")
		return
	}
	sess, _ := ps.currentSession(r)
	if sess == nil {
		fail("unauthenticated")
		return
	}
	if sess.csrf == "" || subtle.ConstantTimeCompare([]byte(sess.csrf), []byte(r.Header.Get("X-TEDA-Person-CSRF"))) != 1 {
		fail("not_authorized")
		return
	}
	if req.Action != "inspect" && req.Action != "approve" && req.Action != "revoke" && req.Action != "plan" && req.Action != "receipt" {
		fail("invalid")
		return
	}
	if (req.Action != "inspect" && req.Ref == "") || req.WorkspaceID == "" || req.GoalID == "" {
		fail("invalid")
		return
	}
	ctx := r.Context()
	a, code := ps.authorizeProjectPlan(ctx, r, &req)
	if code != "" {
		fail(code)
		return
	}
	s := ps.svc
	store, err := s.ensureProjectRefStore()
	if err != nil || store == nil {
		fail("not_ready")
		return
	}
	rec, exists, code := ps.currentProjectPlanRecord(ctx, store, a, &req)
	if code != "" {
		fail(code)
		return
	}
	still := func(c context.Context, cur projectref.Record, active bool) (projectref.Record, string) {
		a2, code := ps.authorizeProjectPlan(c, r, &req)
		if code != "" {
			return projectref.Record{}, code
		}
		if a2 != a {
			return projectref.Record{}, "stale"
		}
		rec2, ok, code := ps.currentProjectPlanRecord(c, store, a, &req)
		if code != "" {
			return projectref.Record{}, code
		}
		if !ok || rec2 != cur {
			return projectref.Record{}, "stale"
		}
		if active && rec2.Status != projectref.StatusActive {
			return projectref.Record{}, "stale"
		}
		return rec2, ""
	}
	meta := func(cur projectref.Record) {
		if _, code := still(ctx, cur, false); code != "" {
			fail(code)
			return
		}
		writePersonJSON(w, http.StatusOK, map[string]any{"goal_id": req.GoalID, "spec_revision": req.SpecRevision, "title": a.title, "path": a.permission.Path, "sha256": a.permission.Digest, "model": a.permission.Model, "purpose": a.permission.Purpose, "expires_at": a.expiry, "ref": cur.Ref, "status": string(cur.Status)})
	}
	statusOut := func(cur projectref.Record, status string) {
		if _, code := still(ctx, cur, false); code != "" {
			fail(code)
			return
		}
		writePersonJSON(w, http.StatusOK, map[string]any{"goal_id": req.GoalID, "spec_revision": req.SpecRevision, "status": status})
	}
	if exists && rec.Status.Terminal() {
		if req.Action != "inspect" && req.Action != "revoke" {
			fail("stale")
			return
		}
		if req.Action == "revoke" && req.Ref != rec.Ref {
			fail("stale")
			return
		}
		statusOut(rec, string(rec.Status))
		return
	}
	switch req.Action {
	case "inspect":
		if !exists {
			fact, code := ps.observeProjectPlanFile(ctx, store, a, projectref.Record{}, false)
			if code != "" {
				fail(code)
				return
			}
			out, err := store.Propose(ctx, projectref.ProposeCmd{Scope: a.ledgerScope, ID: a.id, Generation: a.permission.Generation, Target: a.binding.target, File: fact})
			if err != nil {
				fail("not_ready")
				return
			}
			meta(out.Record)
			return
		}
		fact, code := ps.observeProjectPlanFile(ctx, store, a, rec, true)
		if code != "" {
			fail(code)
			return
		}
		if fact != rec.File {
			fail("stale")
			return
		}
		meta(rec)
	case "approve":
		if req.Ref != rec.Ref {
			fail("stale")
			return
		}
		if rec.Status != projectref.StatusPending && rec.Status != projectref.StatusActive {
			fail("stale")
			return
		}
		fact, code := ps.observeProjectPlanFile(ctx, store, a, rec, true)
		if code != "" {
			fail(code)
			return
		}
		if fact != rec.File {
			fail("stale")
			return
		}
		if rec.Status == projectref.StatusActive {
			meta(rec)
			return
		}
		out, err := store.Approve(ctx, projectref.ApproveCmd{Scope: a.ledgerScope, ID: rec.ID, Ref: rec.Ref, ExpectedVersion: rec.Version, Observed: projectref.Observation{Valid: true, Target: a.binding.target, File: fact}})
		if err != nil {
			fail("not_ready")
			return
		}
		cur, code := still(ctx, out.Record, true)
		if code != "" {
			fail(code)
			return
		}
		fact2, code := ps.observeProjectPlanFile(ctx, store, a, cur, true)
		if code != "" {
			fail(code)
			return
		}
		if fact2 != fact {
			fail("stale")
			return
		}
		meta(cur)
	case "revoke":
		if req.Ref != rec.Ref {
			fail("stale")
			return
		}
		out, err := store.Revoke(ctx, projectref.RevokeCmd{Scope: a.ledgerScope, ID: rec.ID, ExpectedVersion: rec.Version})
		if err != nil {
			fail("not_ready")
			return
		}
		statusOut(out.Record, string(projectref.StatusRevoked))
	case "plan", "receipt":
		if req.Ref != rec.Ref || rec.Status != projectref.StatusActive {
			fail("stale")
			return
		}
		cur, code := still(ctx, rec, true)
		if code != "" {
			fail(code)
			return
		}
		fact, code := ps.observeProjectPlanFile(ctx, store, a, cur, true)
		if code != "" {
			fail(code)
			return
		}
		if fact != cur.File {
			fail("stale")
			return
		}
		cur, code = still(ctx, cur, true)
		if code != "" {
			fail(code)
			return
		}
		data, code := ps.readProjectPlanFile(ctx, store, a, cur)
		if code != "" {
			fail(code)
			return
		}
		admit := func(c context.Context) bool {
			rec2, code := still(c, cur, true)
			if code != "" {
				return false
			}
			fact2, code := ps.observeProjectPlanFile(c, store, a, rec2, true)
			return code == "" && fact2 == rec2.File
		}
		out, prob := s.runPersonFilePlan(ctx, req, string(data), admit)
		if !admit(ctx) {
			_, code := still(ctx, cur, true)
			if code == "" {
				code = "stale"
			}
			fail(code)
			return
		}
		if prob != nil {
			fail("plan_failed")
			return
		}
		writePersonJSON(w, http.StatusOK, out)
	}
}

func (ps *personSite) authorizeProjectPlan(ctx context.Context, r *http.Request, req *projectPlanRequest) (projectPlanAuth, string) {
	var zero projectPlanAuth
	s := ps.svc
	if s == nil || s.chat == nil {
		return zero, "not_ready"
	}
	tokenHash := personTokenKeyCookie(r)
	scope, err := s.resolvePerson(ctx, verifiedPerson{tokenHash: tokenHash}, personAccessPurposeRead)
	if err != nil {
		return zero, "unauthenticated"
	}
	now := time.Now()
	_, lstore, cfg, entry, err := s.validateScopeStillLive(ctx, scope, now)
	if lstore != nil {
		lstore.Close()
	}
	if err != nil {
		return zero, "not_authorized"
	}
	if cfg == nil || cfg.ProjectPlan == nil {
		return zero, "not_authorized"
	}
	perm := cfg.ProjectPlan
	expiry := cfg.ExpiresAt
	if entry.ExpiresAt.Before(expiry) {
		expiry = entry.ExpiresAt
	}
	if perm.ExpiresAt.Before(expiry) {
		expiry = perm.ExpiresAt
	}
	expiry = expiry.UTC()
	if req.WorkspaceID != scope.WorkspaceID || req.GoalID != perm.GoalID || req.SpecRevision != perm.SpecRevision ||
		perm.PersonID != scope.PersonID || perm.EntryID != scope.EntryID || perm.EntryGeneration != scope.EntryGeneration ||
		perm.Generation == 0 || perm.Purpose != ProjectRefPurpose || !expiry.After(now) ||
		perm.Path == "" || perm.Model == "" || perm.BaseURL == "" || len(perm.Digest) != 64 || strings.Trim(perm.Digest, "0123456789abcdef") != "" {
		return zero, "not_authorized"
	}
	l3 := s.chat.L3Config()
	if l3.Mode != l3model.ModeIndependent {
		return zero, "not_ready"
	}
	if l3.Model.Model != perm.Model || l3.Model.BaseURL != perm.BaseURL {
		return zero, "not_authorized"
	}
	ws := s.collabProject(scope.ProjectRef)
	if ws == nil {
		return zero, "not_authorized"
	}
	root, base := cleanRealPath(ws.Root), cleanRealPath(s.cfg.Workspace)
	if root == "" || root != base {
		return zero, "not_authorized"
	}
	rel, err := projectRefRelativePath(perm.Path)
	if err != nil || rel != perm.Path {
		return zero, "not_authorized"
	}
	rel, err = webResourceRelative(s.cfg.Workspace, perm.Path)
	if err != nil || rel != perm.Path {
		return zero, "not_authorized"
	}
	lowerPath := strings.ToLower(perm.Path)
	if !strings.HasSuffix(lowerPath, ".md") && !strings.HasSuffix(lowerPath, ".markdown") && !strings.HasSuffix(lowerPath, ".txt") {
		return zero, "not_authorized"
	}
	if s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return zero, "not_ready"
	}
	if err := s.tasks.cfg.Runtime.CheckPersonProjectPlanFile(s.cfg.Workspace, perm.Path); err != nil {
		return zero, "not_ready"
	}
	binding, prob := s.BindProjectRefGoal(req.WorkspaceID, req.InstanceID, req.GoalID)
	if prob != nil {
		return zero, "not_authorized"
	}
	if binding.target.SpecRevision != strconv.FormatUint(req.SpecRevision, 10) {
		return zero, "stale"
	}
	g, prob := s.activeProjectRefGoal(req.GoalID)
	if prob != nil {
		return zero, "not_authorized"
	}
	if g.SpecRevision != req.SpecRevision {
		return zero, "stale"
	}
	raw, err := json.Marshal([]string{"person-project-plan-v1", scope.SpaceID, scope.ProjectRef, scope.PersonID, scope.EntryID, req.GoalID})
	if err != nil {
		return zero, "not_ready"
	}
	ledgerScope := projectref.Scope{Subject: shortHash("pp-sub-", string(raw), 32), Workspace: scope.WorkspaceID}
	raw2, err := json.Marshal([]any{"v1", ledgerScope, scope, entry.CredentialID, *perm, binding.target, expiry.UTC()})
	if err != nil {
		return zero, "not_ready"
	}
	p := *perm
	p.ExpiresAt = p.ExpiresAt.UTC()
	return projectPlanAuth{binding: binding, ledgerScope: ledgerScope, permission: p, title: g.Title, expiry: expiry, id: shortHash("pp-", string(raw2), 32), goalRevision: g.Revision}, ""
}

func (ps *personSite) currentProjectPlanRecord(ctx context.Context, store *projectref.Store, a projectPlanAuth, req *projectPlanRequest) (projectref.Record, bool, string) {
	records, err := store.RecordsByGoal(ctx, a.ledgerScope, req.GoalID)
	if err != nil {
		return projectref.Record{}, false, "not_ready"
	}
	if len(records) == 0 {
		if req.Action == "inspect" {
			return projectref.Record{}, false, ""
		}
		return projectref.Record{}, false, "stale"
	}
	last := records[len(records)-1]
	if last.Generation > a.permission.Generation {
		return projectref.Record{}, false, "stale"
	}
	if last.Generation == a.permission.Generation {
		if last.ID != a.id || last.Target != a.binding.target || last.File.Path != a.permission.Path {
			return projectref.Record{}, false, "stale"
		}
		return last, true, ""
	}
	if req.Action != "inspect" {
		return projectref.Record{}, false, "stale"
	}
	return projectref.Record{}, false, ""
}

func (ps *personSite) observeProjectPlanFile(ctx context.Context, store *projectref.Store, a projectPlanAuth, rec projectref.Record, exists bool) (projectref.FileFact, string) {
	s := ps.svc
	p, prob := s.PreviewProjectRefGoalFile(ctx, a.binding, a.permission.Path)
	bad := func() string {
		if exists {
			_, err := store.Refresh(ctx, projectref.RefreshCmd{Scope: a.ledgerScope, ID: rec.ID, ExpectedVersion: rec.Version, Observed: projectref.Observation{Valid: false}})
			if err != nil {
				return "not_ready"
			}
		}
		return "stale"
	}
	if prob != nil {
		return projectref.FileFact{}, bad()
	}
	if p.Size < 1 || p.Size > 8192 || p.Path != a.permission.Path || p.Digest != a.permission.Digest || p.Identity == "" || p.Purpose != ProjectRefPurpose {
		return projectref.FileFact{}, bad()
	}
	fact := projectref.FileFact{Path: p.Path, Digest: p.Digest, Identity: p.Identity}
	if exists && (rec.Target != a.binding.target || rec.File.Path != fact.Path || rec.File.Digest != fact.Digest || rec.File.Identity != fact.Identity) {
		return projectref.FileFact{}, bad()
	}
	return fact, ""
}

func (ps *personSite) readProjectPlanFile(ctx context.Context, store *projectref.Store, a projectPlanAuth, rec projectref.Record) ([]byte, string) {
	s := ps.svc
	bad := func() string {
		_, err := store.Refresh(ctx, projectref.RefreshCmd{Scope: a.ledgerScope, ID: rec.ID, ExpectedVersion: rec.Version, Observed: projectref.Observation{Valid: false}})
		if err != nil {
			return "not_ready"
		}
		return "stale"
	}
	if rec.File.Path != a.permission.Path || rec.File.Digest != a.permission.Digest || rec.File.Identity == "" {
		return nil, bad()
	}
	f, err := s.openWebResource(a.permission.Path)
	if err != nil || f == nil {
		return nil, bad()
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, bad()
	}
	rawID, ok := projectRefFileIdentity(info)
	if !ok || rawID == "" || "opaque:"+shortHash("", rawID, 32) != rec.File.Identity {
		return nil, bad()
	}
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(data) < 1 || len(data) > 8192 {
		return nil, bad()
	}
	text := string(data)
	if !utf8.Valid(data) || strings.IndexByte(text, 0) >= 0 || shortHash("", text, 32) != a.permission.Digest {
		return nil, bad()
	}
	return data, ""
}
